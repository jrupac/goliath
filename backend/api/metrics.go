package api

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	log "github.com/jrupac/goliath/logging"
	"github.com/jrupac/goliath/models"
	"github.com/jrupac/goliath/storage"
	"github.com/prometheus/client_golang/prometheus"
)

const readingActivityRefreshInterval = time.Minute

type activityWindow struct {
	name string
	days int // 0 means all-time
}

var activityWindows = []activityWindow{
	{name: "30d", days: 30},
	{name: "180d", days: 180},
	{name: "365d", days: 365},
	{name: "all", days: 0},
}

var (
	// Operational counters for short-term rate/timeseries views.
	articlesMarkedReadMetric = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "articles_marked_read_total",
			Help: "Total articles marked read, labeled by username and scope (individual, feed, folder).",
		},
		[]string{"username", "scope"},
	)
	articlesSavedMetric = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "articles_saved_total",
			Help: "Total articles saved/starred by the user.",
		},
		[]string{"username"},
	)

	// Durable DB-backed reading activity gauges across rolling and all-time windows.
	readingActivityHeatmapMetric = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "reading_activity_heatmap",
			Help: "Individual articles read by ISO day of week (1-Mon..7-Sun) and local hour (00..23) over a rolling or all-time window.",
		},
		[]string{"username", "window", "day_of_week", "hour_of_day"},
	)
	readingActivityTotalMetric = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "reading_activity_total",
			Help: "Exact count of articles read or saved over a rolling or all-time window, by scope (individual, feed, folder, bulk, saved).",
		},
		[]string{"username", "window", "scope"},
	)
	readingActivityStreakMetric = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "reading_activity_streak_days",
			Help: "Consecutive calendar days with at least one individual article read, by kind (current, longest).",
		},
		[]string{"username", "kind"},
	)
	readingActivityActiveDaysMetric = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "reading_activity_active_days",
			Help: "Number of distinct calendar days with at least one individual article read over a rolling or all-time window.",
		},
		[]string{"username", "window"},
	)
	readingActivityByFeedMetric = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "reading_activity_by_feed",
			Help: "Exact count of articles read or saved per feed over a rolling or all-time window, by scope (individual, bulk, saved).",
		},
		[]string{"username", "window", "feed_id", "feed_title", "scope"},
	)

	initializedUsers sync.Map

	feedActivityMu   sync.Mutex
	activeFeedLabels = map[feedActivityLabelKey]struct{}{}
)

type feedActivityLabelKey struct {
	username  string
	window    string
	feedID    string
	feedTitle string
	scope     string
}

func init() {
	prometheus.MustRegister(articlesMarkedReadMetric)
	prometheus.MustRegister(articlesSavedMetric)
	prometheus.MustRegister(readingActivityHeatmapMetric)
	prometheus.MustRegister(readingActivityTotalMetric)
	prometheus.MustRegister(readingActivityStreakMetric)
	prometheus.MustRegister(readingActivityActiveDaysMetric)
	prometheus.MustRegister(readingActivityByFeedMetric)
}

// InitUserMetrics seeds the short-term counter series for a user at zero so
// initial scrapes report zero rather than absent series.
func InitUserMetrics(username string) {
	if _, loaded := initializedUsers.LoadOrStore(username, true); loaded {
		return
	}
	for _, scope := range []string{models.ReadScopeIndividual, models.ReadScopeFeed, models.ReadScopeFolder} {
		articlesMarkedReadMetric.WithLabelValues(username, scope).Add(0)
	}
	articlesSavedMetric.WithLabelValues(username).Add(0)
}

// StartReadingActivityRefresher immediately populates the durable reading
// activity gauges from the database and refreshes them periodically until ctx
// is cancelled.
func StartReadingActivityRefresher(ctx context.Context, d storage.Database) {
	refreshReadingActivityMetrics(d, time.Now())

	ticker := time.NewTicker(readingActivityRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			refreshReadingActivityMetrics(d, now)
		}
	}
}

func refreshReadingActivityMetrics(d storage.Database, now time.Time) {
	users, err := d.GetAllUsers()
	if err != nil {
		log.Warningf("Failed to list users for reading activity metrics: %s", err)
		return
	}

	today := localCalendarDate(now.In(storage.ActivityLocation()))
	nextFeedLabels := make(map[feedActivityLabelKey]struct{})

	for _, u := range users {
		InitUserMetrics(u.Username)

		buckets, err := d.GetReadingActivityForUser(u)
		if err != nil {
			log.Warningf("Failed to query reading activity for %s: %s", u.Username, err)
		} else {
			summary := summarizeReadingActivity(buckets, today)
			publishReadingActivitySummary(u.Username, summary)
		}

		feedRows, err := d.GetFeedReadActivityForUser(u)
		if err != nil {
			log.Warningf("Failed to query feed reading activity for %s: %s", u.Username, err)
		} else {
			feedSummary := summarizeFeedReadActivity(feedRows, today)
			publishFeedReadActivitySummary(u.Username, feedSummary, nextFeedLabels)
		}
	}

	// Remove any feed label series that are no longer active (e.g. renamed or
	// unsubscribed feeds, or counts that rolled out of a window) without ever
	// resetting the whole metric vector mid-scrape.
	feedActivityMu.Lock()
	for old := range activeFeedLabels {
		if _, ok := nextFeedLabels[old]; !ok {
			readingActivityByFeedMetric.DeleteLabelValues(
				old.username, old.window, old.feedID, old.feedTitle, old.scope,
			)
		}
	}
	activeFeedLabels = nextFeedLabels
	feedActivityMu.Unlock()
}

// localCalendarDate normalizes a timestamp to UTC midnight of its calendar date
// so date arithmetic and map keys are unaffected by DST transitions.
func localCalendarDate(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func isoDayLabel(d time.Time) string {
	wd := d.Weekday()
	iso := int(wd)
	if iso == 0 {
		iso = 7
	}
	return fmt.Sprintf("%d-%s", iso, wd.String()[:3])
}

var allISODayLabels = []string{"1-Mon", "2-Tue", "3-Wed", "4-Thu", "5-Fri", "6-Sat", "7-Sun"}

type windowActivitySummary struct {
	heatmap    [7][24]int64
	totals     map[string]int64
	activeDays int
}

type readingActivitySummary struct {
	windows       map[string]*windowActivitySummary
	currentStreak int
	longestStreak int
}

func summarizeReadingActivity(buckets []models.ReadingActivityBucket, today time.Time) readingActivitySummary {
	out := readingActivitySummary{
		windows: make(map[string]*windowActivitySummary, len(activityWindows)),
	}
	activeSets := make(map[string]map[time.Time]struct{}, len(activityWindows))
	for _, w := range activityWindows {
		out.windows[w.name] = &windowActivitySummary{
			totals: map[string]int64{
				models.ReadScopeIndividual: 0,
				models.ReadScopeFeed:       0,
				models.ReadScopeFolder:     0,
				models.ReadScopeBulk:       0,
				models.ReadScopeSaved:      0,
			},
		}
		activeSets[w.name] = make(map[time.Time]struct{})
	}

	allIndividualDays := make(map[time.Time]struct{})

	for _, b := range buckets {
		if b.Count <= 0 {
			continue
		}
		d := localCalendarDate(b.Date)
		if b.Scope == models.ReadScopeIndividual {
			allIndividualDays[d] = struct{}{}
		}

		isoIdx := int(d.Weekday()) - 1
		if isoIdx < 0 {
			isoIdx = 6 // Sunday
		}

		for _, w := range activityWindows {
			if w.days > 0 {
				cutoff := today.AddDate(0, 0, -(w.days - 1))
				if d.Before(cutoff) || d.After(today) {
					continue
				}
			}
			ws := out.windows[w.name]
			switch b.Scope {
			case models.ReadScopeIndividual:
				ws.totals[models.ReadScopeIndividual] += b.Count
				if b.Hour >= 0 && b.Hour < 24 {
					ws.heatmap[isoIdx][b.Hour] += b.Count
				}
				activeSets[w.name][d] = struct{}{}
			case models.ReadScopeFeed:
				ws.totals[models.ReadScopeFeed] += b.Count
				ws.totals[models.ReadScopeBulk] += b.Count
			case models.ReadScopeFolder:
				ws.totals[models.ReadScopeFolder] += b.Count
				ws.totals[models.ReadScopeBulk] += b.Count
			case models.ReadScopeSaved:
				ws.totals[models.ReadScopeSaved] += b.Count
			}
		}
	}

	for _, w := range activityWindows {
		out.windows[w.name].activeDays = len(activeSets[w.name])
	}
	out.currentStreak, out.longestStreak = computeStreaks(allIndividualDays, today)
	return out
}

// computeStreaks computes the current and longest runs of consecutive calendar
// days present in days. The current streak stays alive if the most recent
// active day is today or yesterday so it does not drop to zero before today's
// first read.
func computeStreaks(days map[time.Time]struct{}, today time.Time) (current, longest int) {
	if len(days) == 0 {
		return 0, 0
	}

	sorted := make([]time.Time, 0, len(days))
	for d := range days {
		sorted = append(sorted, d)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Before(sorted[j]) })

	run := 1
	longest = 1
	for i := 1; i < len(sorted); i++ {
		if sorted[i].Equal(sorted[i-1].AddDate(0, 0, 1)) {
			run++
		} else {
			run = 1
		}
		if run > longest {
			longest = run
		}
	}

	// Count backwards from today if active today, otherwise from yesterday.
	cursor := today
	if _, ok := days[cursor]; !ok {
		cursor = today.AddDate(0, 0, -1)
	}
	for {
		if _, ok := days[cursor]; !ok {
			break
		}
		current++
		cursor = cursor.AddDate(0, 0, -1)
	}
	return current, longest
}

func publishReadingActivitySummary(username string, s readingActivitySummary) {
	readingActivityStreakMetric.WithLabelValues(username, "current").Set(float64(s.currentStreak))
	readingActivityStreakMetric.WithLabelValues(username, "longest").Set(float64(s.longestStreak))

	for _, w := range activityWindows {
		ws := s.windows[w.name]
		readingActivityActiveDaysMetric.WithLabelValues(username, w.name).Set(float64(ws.activeDays))
		for scope, total := range ws.totals {
			readingActivityTotalMetric.WithLabelValues(username, w.name, scope).Set(float64(total))
		}
		for dayIdx, dayLabel := range allISODayLabels {
			for h := 0; h < 24; h++ {
				hourLabel := fmt.Sprintf("%02d", h)
				readingActivityHeatmapMetric.WithLabelValues(username, w.name, dayLabel, hourLabel).
					Set(float64(ws.heatmap[dayIdx][h]))
			}
		}
	}
}

type feedWindowKey struct {
	window string
	feedID models.FeedId
}

type feedWindowCounts struct {
	title      string
	individual int64
	bulk       int64
	saved      int64
}

func summarizeFeedReadActivity(rows []models.FeedReadActivityRow, today time.Time) map[feedWindowKey]*feedWindowCounts {
	out := make(map[feedWindowKey]*feedWindowCounts)
	for _, r := range rows {
		if r.Count <= 0 {
			continue
		}
		d := localCalendarDate(r.Date)
		for _, w := range activityWindows {
			if w.days > 0 {
				cutoff := today.AddDate(0, 0, -(w.days - 1))
				if d.Before(cutoff) || d.After(today) {
					continue
				}
			}
			key := feedWindowKey{window: w.name, feedID: r.FeedID}
			c, ok := out[key]
			if !ok {
				c = &feedWindowCounts{title: r.FeedTitle}
				out[key] = c
			}
			switch r.Scope {
			case models.ReadScopeIndividual:
				c.individual += r.Count
			case models.ReadScopeBulk:
				c.bulk += r.Count
			case models.ReadScopeSaved:
				c.saved += r.Count
			}
		}
	}
	return out
}

func publishFeedReadActivitySummary(
	username string,
	summary map[feedWindowKey]*feedWindowCounts,
	seen map[feedActivityLabelKey]struct{},
) {
	for key, counts := range summary {
		feedIDStr := strconv.FormatInt(int64(key.feedID), 10)
		scopes := []struct {
			name  string
			value int64
		}{
			{models.ReadScopeIndividual, counts.individual},
			{models.ReadScopeBulk, counts.bulk},
			{models.ReadScopeSaved, counts.saved},
		}
		for _, sc := range scopes {
			lk := feedActivityLabelKey{
				username:  username,
				window:    key.window,
				feedID:    feedIDStr,
				feedTitle: counts.title,
				scope:     sc.name,
			}
			seen[lk] = struct{}{}
			readingActivityByFeedMetric.WithLabelValues(
				lk.username, lk.window, lk.feedID, lk.feedTitle, lk.scope,
			).Set(float64(sc.value))
		}
	}
}
