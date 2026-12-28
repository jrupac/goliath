package api

import (
	"testing"
	"time"

	"github.com/jrupac/goliath/models"
)

func dateUTC(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func TestComputeStreaks(t *testing.T) {
	today := dateUTC(2026, 12, 27)

	cases := []struct {
		name        string
		days        []time.Time
		wantCurrent int
		wantLongest int
	}{
		{
			name:        "empty",
			days:        nil,
			wantCurrent: 0,
			wantLongest: 0,
		},
		{
			name:        "active today and consecutive",
			days:        []time.Time{dateUTC(2026, 12, 25), dateUTC(2026, 12, 26), dateUTC(2026, 12, 27)},
			wantCurrent: 3,
			wantLongest: 3,
		},
		{
			name:        "active through yesterday stays alive",
			days:        []time.Time{dateUTC(2026, 12, 24), dateUTC(2026, 12, 25), dateUTC(2026, 12, 26)},
			wantCurrent: 3,
			wantLongest: 3,
		},
		{
			name: "broken current streak preserves longer past streak",
			days: []time.Time{
				dateUTC(2026, 12, 1), dateUTC(2026, 12, 2), dateUTC(2026, 12, 3), dateUTC(2026, 12, 4),
				dateUTC(2026, 12, 20), dateUTC(2026, 12, 21),
			},
			wantCurrent: 0,
			wantLongest: 4,
		},
		{
			name: "short current streak after longer past streak",
			days: []time.Time{
				dateUTC(2026, 11, 1), dateUTC(2026, 11, 2), dateUTC(2026, 11, 3), dateUTC(2026, 11, 4), dateUTC(2026, 11, 5),
				dateUTC(2026, 12, 26), dateUTC(2026, 12, 27),
			},
			wantCurrent: 2,
			wantLongest: 5,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			daySet := make(map[time.Time]struct{}, len(tc.days))
			for _, d := range tc.days {
				daySet[d] = struct{}{}
			}
			cur, longest := computeStreaks(daySet, today)
			if cur != tc.wantCurrent || longest != tc.wantLongest {
				t.Errorf("computeStreaks = (%d, %d), want (%d, %d)", cur, longest, tc.wantCurrent, tc.wantLongest)
			}
		})
	}
}

func TestSummarizeReadingActivityWindows(t *testing.T) {
	// 2026-12-27 is a Sunday (iso index 6).
	today := dateUTC(2026, 12, 27)
	buckets := []models.ReadingActivityBucket{
		// Today (within all windows)
		{Date: today, Hour: 9, Scope: models.ReadScopeIndividual, Count: 5},
		{Date: today, Hour: 9, Scope: models.ReadScopeFeed, Count: 12},
		{Date: today, Hour: 21, Scope: models.ReadScopeSaved, Count: 2},
		// 10 days ago (within 30d, 180d, 365d, all)
		{Date: today.AddDate(0, 0, -10), Hour: 8, Scope: models.ReadScopeIndividual, Count: 4},
		{Date: today.AddDate(0, 0, -10), Hour: 8, Scope: models.ReadScopeFolder, Count: 20},
		// 60 days ago (outside 30d, inside 180d/365d/all)
		{Date: today.AddDate(0, 0, -60), Hour: 9, Scope: models.ReadScopeIndividual, Count: 7},
		// 400 days ago (only in "all")
		{Date: today.AddDate(0, 0, -400), Hour: 9, Scope: models.ReadScopeIndividual, Count: 11},
	}

	got := summarizeReadingActivity(buckets, today)

	if w := got.windows["30d"]; w.totals[models.ReadScopeIndividual] != 9 || w.totals[models.ReadScopeBulk] != 32 || w.totals[models.ReadScopeSaved] != 2 || w.activeDays != 2 {
		t.Errorf("30d summary = totals=%v activeDays=%d, want ind=9 bulk=32 saved=2 active=2", w.totals, w.activeDays)
	}
	if w := got.windows["180d"]; w.totals[models.ReadScopeIndividual] != 16 || w.activeDays != 3 {
		t.Errorf("180d summary = ind=%d active=%d, want ind=16 active=3", w.totals[models.ReadScopeIndividual], w.activeDays)
	}
	if w := got.windows["all"]; w.totals[models.ReadScopeIndividual] != 27 || w.activeDays != 4 {
		t.Errorf("all summary = ind=%d active=%d, want ind=27 active=4", w.totals[models.ReadScopeIndividual], w.activeDays)
	}
	// Sunday 09:00 should hold today's 5 reads in 30d.
	if v := got.windows["30d"].heatmap[6][9]; v != 5 {
		t.Errorf("30d Sunday 09:00 heatmap = %d, want 5", v)
	}
	if got.currentStreak != 1 || got.longestStreak != 1 {
		t.Errorf("streaks = (%d, %d), want (1, 1)", got.currentStreak, got.longestStreak)
	}
}

func TestSummarizeFeedReadActivity(t *testing.T) {
	today := dateUTC(2026, 12, 27)
	rows := []models.FeedReadActivityRow{
		{Date: today, FeedID: 1, FeedTitle: "Alpha", Scope: models.ReadScopeIndividual, Count: 6},
		{Date: today, FeedID: 1, FeedTitle: "Alpha", Scope: models.ReadScopeBulk, Count: 2},
		{Date: today.AddDate(0, 0, -45), FeedID: 1, FeedTitle: "Alpha", Scope: models.ReadScopeIndividual, Count: 10},
		{Date: today, FeedID: 2, FeedTitle: "Beta", Scope: models.ReadScopeBulk, Count: 30},
	}

	got := summarizeFeedReadActivity(rows, today)

	alpha30 := got[feedWindowKey{window: "30d", feedID: 1}]
	if alpha30 == nil || alpha30.individual != 6 || alpha30.bulk != 2 {
		t.Errorf("Alpha 30d = %+v, want ind=6 bulk=2", alpha30)
	}
	alpha180 := got[feedWindowKey{window: "180d", feedID: 1}]
	if alpha180 == nil || alpha180.individual != 16 || alpha180.bulk != 2 {
		t.Errorf("Alpha 180d = %+v, want ind=16 bulk=2", alpha180)
	}
	beta30 := got[feedWindowKey{window: "30d", feedID: 2}]
	if beta30 == nil || beta30.individual != 0 || beta30.bulk != 30 {
		t.Errorf("Beta 30d = %+v, want ind=0 bulk=30", beta30)
	}
}
