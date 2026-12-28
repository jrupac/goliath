package storage

import (
	"database/sql"
	"flag"
	"fmt"
	"sync"
	"time"
	_ "time/tzdata"

	log "github.com/jrupac/goliath/logging"
	"github.com/jrupac/goliath/models"
	"github.com/lib/pq"
)

var activityTimezone = flag.String(
	"activityTimezone",
	"America/New_York",
	"IANA timezone used to bucket reading activity by local date and hour.",
)

var (
	activityLocOnce sync.Once
	activityLoc     *time.Location
)

// ActivityLocation returns the configured timezone for reading activity
// buckets, falling back to a fixed EST offset if the timezone cannot be loaded.
func ActivityLocation() *time.Location {
	activityLocOnce.Do(func() {
		loc, err := time.LoadLocation(*activityTimezone)
		if err != nil {
			log.Warningf("Failed to load activityTimezone %q (%s); falling back to EST", *activityTimezone, err)
			loc = time.FixedZone("EST", -5*60*60)
		}
		activityLoc = loc
	})
	return activityLoc
}

func activityBucketForTime(t time.Time) (dateStr string, hour int) {
	local := t.In(ActivityLocation())
	return local.Format("2006-01-02"), local.Hour()
}

// tallyFeedRows drains a `RETURNING feed` result set into per-feed counts and
// the total number of rows affected.
func tallyFeedRows(rows *sql.Rows) (map[models.FeedId]int64, int64, error) {
	defer rows.Close()
	counts := make(map[models.FeedId]int64)
	var total int64
	for rows.Next() {
		var feedID models.FeedId
		if err := rows.Scan(&feedID); err != nil {
			return nil, 0, err
		}
		counts[feedID]++
		total++
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return counts, total, nil
}

// recordReadingActivity upserts newly marked article counts into the durable
// ReadingActivity and FeedReadActivity tables. Failures are logged rather than
// returned so that analytics bookkeeping never breaks an already-applied mark.
func (crdb *Crdb) recordReadingActivity(
	userID models.UserId,
	at time.Time,
	activityScope string,
	feedScope string,
	feedCounts map[models.FeedId]int64,
) {
	var total int64
	for _, c := range feedCounts {
		total += c
	}
	if total == 0 {
		return
	}

	dateStr, hour := activityBucketForTime(at)

	_, err := crdb.db.Exec(
		`INSERT INTO ReadingActivity (userid, bucket_date, hour, scope, count)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (userid, bucket_date, hour, scope)
		 DO UPDATE SET count = ReadingActivity.count + EXCLUDED.count`,
		userID, dateStr, hour, activityScope, total,
	)
	if err != nil {
		log.Warningf("Failed to record ReadingActivity for user %s: %s", userID, err)
	}

	feedIDs := make([]int64, 0, len(feedCounts))
	counts := make([]int64, 0, len(feedCounts))
	for fid, c := range feedCounts {
		if c <= 0 {
			continue
		}
		feedIDs = append(feedIDs, int64(fid))
		counts = append(counts, c)
	}
	if len(feedIDs) == 0 {
		return
	}

	_, err = crdb.db.Exec(
		`INSERT INTO FeedReadActivity (userid, bucket_date, feedid, scope, count)
		 SELECT $1, $2, f, $5, c
		 FROM unnest($3::int[], $4::int[]) AS t(f, c)
		 ON CONFLICT (userid, bucket_date, feedid, scope)
		 DO UPDATE SET count = FeedReadActivity.count + EXCLUDED.count`,
		userID, dateStr, pq.Array(feedIDs), pq.Array(counts), feedScope,
	)
	if err != nil {
		log.Warningf("Failed to record FeedReadActivity for user %s: %s", userID, err)
	}
}

// GetReadingActivityForUser returns every rolled-up (date, hour, scope) count
// recorded for the user.
func (crdb *Crdb) GetReadingActivityForUser(u models.User) ([]models.ReadingActivityBucket, error) {
	defer logElapsedTime(time.Now(), "GetReadingActivityForUser")

	rows, err := crdb.db.Query(
		`SELECT bucket_date, hour, scope, count
		 FROM ReadingActivity
		 WHERE userid = $1`,
		u.UserId,
	)
	if err != nil {
		return nil, fmt.Errorf("querying ReadingActivity: %w", err)
	}
	defer rows.Close()

	var result []models.ReadingActivityBucket
	for rows.Next() {
		var b models.ReadingActivityBucket
		if err := rows.Scan(&b.Date, &b.Hour, &b.Scope, &b.Count); err != nil {
			return nil, err
		}
		result = append(result, b)
	}
	return result, rows.Err()
}

// GetFeedReadActivityForUser returns rolled-up per-feed reading counts for
// every active (non-deleted) feed of the user.
func (crdb *Crdb) GetFeedReadActivityForUser(u models.User) ([]models.FeedReadActivityRow, error) {
	defer logElapsedTime(time.Now(), "GetFeedReadActivityForUser")

	rows, err := crdb.db.Query(
		`SELECT a.bucket_date, a.feedid, COALESCE(f.title, ''), a.scope, a.count
		 FROM FeedReadActivity AS a
		 INNER JOIN Feed AS f ON f.userid = a.userid AND f.id = a.feedid
		 WHERE a.userid = $1 AND f.deleted IS NULL`,
		u.UserId,
	)
	if err != nil {
		return nil, fmt.Errorf("querying FeedReadActivity: %w", err)
	}
	defer rows.Close()

	var result []models.FeedReadActivityRow
	for rows.Next() {
		var r models.FeedReadActivityRow
		if err := rows.Scan(&r.Date, &r.FeedID, &r.FeedTitle, &r.Scope, &r.Count); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
