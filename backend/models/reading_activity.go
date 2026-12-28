package models

import "time"

// Reading activity scopes persisted in the rollup tables.
const (
	ReadScopeIndividual = "individual"
	ReadScopeFeed       = "feed"
	ReadScopeFolder     = "folder"
	ReadScopeBulk       = "bulk"
	ReadScopeSaved      = "saved"
)

// ReadingActivityBucket is one (date, hour, scope) count from ReadingActivity.
type ReadingActivityBucket struct {
	Date  time.Time
	Hour  int
	Scope string
	Count int64
}

// FeedReadActivityRow is one (date, feed, scope) count from FeedReadActivity.
type FeedReadActivityRow struct {
	Date      time.Time
	FeedID    FeedId
	FeedTitle string
	Scope     string
	Count     int64
}
