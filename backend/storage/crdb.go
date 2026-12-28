package storage

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"text/template"
	"time"

	log "github.com/jrupac/goliath/logging"
	"github.com/jrupac/goliath/models"
	"github.com/jrupac/goliath/opml"
	"github.com/jrupac/goliath/schema"
	"github.com/lib/pq"
)

// MaxFetchedRows is the most rows a single content read returns. A handler
// taking a page size from a client must clamp to it rather than pass the
// client's number through, since nothing on the wire bounds what is asked for.
const MaxFetchedRows = 10000

const (
	dialect            = "postgres"
	slowOpLogThreshold = 50 * time.Millisecond
	retryBackoff       = 1 * time.Second
	maxOperationTime   = 30 * time.Second
)

// Crdb is a wrapper type around a database connection.
type Crdb struct {
	db *sql.DB
}

// Open opens a connection to the given database path and tests connectivity.
func (crdb *Crdb) Open(dbPath string) error {
	var d *sql.DB
	var err error

	i := 0
	for i < *openRetries {
		d, err = sql.Open(dialect, dbPath)
		if err == nil {
			break
		}
		log.Warningf("sql.Open got error: %v, waiting 1s and retrying...", err)
		time.Sleep(retryBackoff)
		i += 1
	}

	if d == nil || err != nil {
		log.Errorf("could not open DB after %d retries, failing.", *openRetries)
		return err
	} else {
		log.Infof("Successfully connected to DB!")
	}

	i = 0
	for i < *pingRetries {
		err = d.Ping()
		if err == nil {
			break
		}

		log.Warningf("sql.Ping got error: %v, waiting 1s and retrying...", err)
		time.Sleep(retryBackoff)
		i += 1
	}

	if err != nil {
		log.Errorf("could not ping DB after %d retries, failing.", *pingRetries)
		return err
	} else {
		log.Infof("Successfully pinged DB!")
	}

	crdb.db = d
	return nil
}

// Close closes the database connection.
func (crdb *Crdb) Close() error {
	return crdb.db.Close()
}

// GetSchemaVersions returns the migrations the database records having had. A
// database without the tracking table has recorded none, which is a state to
// report rather than a failure to query.
func (crdb *Crdb) GetSchemaVersions() ([]schema.Applied, error) {
	defer logElapsedTime(time.Now(), "GetSchemaVersions")

	rows, err := crdb.db.Query(
		`SELECT version, name, breaks_older_binaries FROM SchemaVersion ORDER BY version`)
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "42P01" { // undefined_table
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer closeSilent(rows)

	var applied []schema.Applied
	for rows.Next() {
		var a schema.Applied
		if err = rows.Scan(&a.Version, &a.Name, &a.BreaksOlderBinaries); err != nil {
			return nil, err
		}
		applied = append(applied, a)
	}
	return applied, rows.Err()
}

/*******************************************************************************
 * User management
 ******************************************************************************/

// ErrUserExists reports an attempt to add a user whose name is already taken,
// ignoring case.
var ErrUserExists = errors.New("a user with that name already exists")

// ErrUserPendingPurge reports an attempt to add a user whose name, ignoring
// case, belongs to a deleted user not yet purged. The name is kept for them so
// that they can be restored.
var ErrUserPendingPurge = errors.New("a deleted user with that name has not yet been purged")

// txRetries bounds how many times a transaction that lost a serialization
// conflict is run again before its error is returned.
const txRetries = 5

// inTx runs fn in a transaction and commits it, running it again from the
// start if the database aborts it to preserve serializability. fn must
// therefore be safe to repeat, which in practice means doing nothing outside
// the transaction.
//
// Each retry waits a random and growing interval first, so that transactions
// which conflicted with each other do not collide again in lockstep.
func (crdb *Crdb) inTx(fn func(ctx context.Context, tx *sql.Tx) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), maxOperationTime)
	defer cancel()

	var err error
	for attempt := range txRetries {
		if attempt > 0 {
			time.Sleep(rand.N(time.Duration(attempt) * 20 * time.Millisecond))
		}
		err = func() error {
			tx, err := crdb.db.BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("failed to begin transaction: %w", err)
			}
			defer rollbackSilent(tx)
			if err = fn(ctx, tx); err != nil {
				return err
			}
			return tx.Commit()
		}()
		var pqErr *pq.Error
		if !errors.As(err, &pqErr) || pqErr.Code.Name() != "serialization_failure" {
			return err
		}
	}
	return err
}

// InsertUser stores a new user along with the rows every user is assumed to
// have, and returns it with its assigned ID.
//
// The root folder and preferences are created in the same transaction as the
// user. Adding a feed files it under the root when no folder is named, and the
// fetcher reads preferences on every fetch, so a user without either would
// exist but fail on the first thing they did.
//
// A name taken ignoring case is refused. The index on the lowered name enforces
// that against a concurrent insert; the check before inserting is what turns it
// into ErrUserExists, and with the index is a point lookup, so adds of
// different names do not contend.
func (crdb *Crdb) InsertUser(u models.User) (models.User, error) {
	defer logElapsedTime(time.Now(), "InsertUser")

	err := crdb.inTx(func(ctx context.Context, tx *sql.Tx) error {
		var deleted sql.NullTime
		query := `SELECT deleted FROM UserTable WHERE lower(username) = lower($1)`
		switch err := tx.QueryRowContext(ctx, query, u.Username).Scan(&deleted); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("failed to check username: %w", err)
		case deleted.Valid:
			return ErrUserPendingPurge
		default:
			return ErrUserExists
		}

		query = `INSERT INTO UserTable (username, key, hashpass) VALUES ($1, $2, $3) RETURNING id`
		if err := tx.QueryRowContext(ctx, query, u.Username, u.Key, u.HashPass).Scan(&u.UserId); err != nil {
			var pqErr *pq.Error
			if errors.As(err, &pqErr) && pqErr.Code.Name() == "unique_violation" {
				return ErrUserExists
			}
			return fmt.Errorf("failed to insert user: %w", err)
		}

		query = `INSERT INTO UserPrefs (userid, mute_words) VALUES ($1, ARRAY[]::STRING[])`
		if _, err := tx.ExecContext(ctx, query, u.UserId); err != nil {
			return fmt.Errorf("failed to insert preferences: %w", err)
		}

		query = `INSERT INTO Folder (userid, name) VALUES ($1, $2)`
		if _, err := tx.ExecContext(ctx, query, u.UserId, models.RootFolder); err != nil {
			return fmt.Errorf("failed to insert root folder: %w", err)
		}
		return nil
	})
	if err != nil {
		return models.User{}, err
	}
	return u, nil
}

// TombstoneUser deletes a user, returning counts of what they hold.
//
// The user is marked rather than removed. Every lookup a credential goes
// through leaves a marked user out, and their sessions are revoked here, so
// they are refused from their next request; but what they own stays until the
// garbage collector purges it. Removing it all at once would hold every row
// they own under lock in one transaction, and keeping it for a while means the
// deletion can be undone.
func (crdb *Crdb) TombstoneUser(u models.User) (models.UserDeletion, error) {
	defer logElapsedTime(time.Now(), "TombstoneUser")

	var del models.UserDeletion
	err := crdb.inTx(func(ctx context.Context, tx *sql.Tx) error {
		del = models.UserDeletion{}

		res, err := tx.ExecContext(ctx, `UPDATE UserTable SET deleted = now() WHERE id = $1 AND deleted IS NULL`, u.UserId)
		if err != nil {
			return fmt.Errorf("failed to mark user deleted: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return sql.ErrNoRows
		}

		query := `SELECT count(*) FROM Session WHERE userid = $1 AND lastseen > $2`
		if err = tx.QueryRowContext(ctx, query, u.UserId, SessionExpiryCutoff()).Scan(&del.Sessions); err != nil {
			return fmt.Errorf("failed to count sessions: %w", err)
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM Session WHERE userid = $1`, u.UserId); err != nil {
			return fmt.Errorf("failed to revoke sessions: %w", err)
		}
		return nil
	})
	if err != nil {
		return del, err
	}

	// Counted after the transaction rather than in it: the counts describe
	// what the user holds rather than decide anything, and counting a large
	// user's articles is not worth holding the transaction open for.
	query := `SELECT count(*) FROM Feed WHERE userid = $1 AND deleted IS NULL`
	if err = crdb.db.QueryRow(query, u.UserId).Scan(&del.Feeds); err != nil {
		return del, fmt.Errorf("failed to count feeds: %w", err)
	}
	// Tombstoned feeds are excluded rather than live ones joined: the planner
	// answers the join by scanning every user's articles.
	query = `SELECT count(*) FROM Article WHERE userid = $1
		AND feed NOT IN (SELECT id FROM Feed WHERE userid = $1 AND deleted IS NOT NULL)`
	if err = crdb.db.QueryRow(query, u.UserId).Scan(&del.Articles); err != nil {
		return del, fmt.Errorf("failed to count articles: %w", err)
	}
	return del, nil
}

// RestoreUser undoes the deletion of the named user and returns them, provided
// they were deleted after cutoff. One deleted before it may already be part-way
// through a purge, so is reported as sql.ErrNoRows, as is anyone not deleted.
func (crdb *Crdb) RestoreUser(username string, cutoff time.Time) (models.User, error) {
	defer logElapsedTime(time.Now(), "RestoreUser")

	var u models.User
	query := `
		UPDATE UserTable SET deleted = NULL
		WHERE username = $1 AND deleted > $2
		RETURNING id, username, key, hashpass
	`
	err := crdb.db.QueryRow(query, username, cutoff).Scan(&u.UserId, &u.Username, &u.Key, &u.HashPass)
	if err != nil {
		return models.User{}, err
	}
	return u, nil
}

// purgeBatchSize bounds how many articles one statement of a purge deletes.
const purgeBatchSize = 10000

// PurgeDeletedUsers removes every user deleted before cutoff, with everything
// they owned, and returns how many users and articles went.
//
// Not one transaction. A deleted user is already invisible to clients and no
// longer fetched, so their data need not disappear all at once, and deleting a
// large user's articles in batches keeps each statement short and each lock
// brief. A purge interrupted part-way is finished by the next: the user row
// goes last, so whatever is left is still found.
func (crdb *Crdb) PurgeDeletedUsers(cutoff time.Time) (int64, int64, error) {
	defer logElapsedTime(time.Now(), "PurgeDeletedUsers")

	rows, err := crdb.db.Query(`SELECT id FROM UserTable WHERE deleted < $1`, cutoff)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to list deleted users: %w", err)
	}
	var ids []models.UserId
	for rows.Next() {
		var id models.UserId
		if err = rows.Scan(&id); err != nil {
			closeSilent(rows)
			return 0, 0, err
		}
		ids = append(ids, id)
	}
	closeSilent(rows)
	if err = rows.Err(); err != nil {
		return 0, 0, err
	}

	var users, articles int64
	for _, id := range ids {
		n, err := crdb.purgeUser(id)
		articles += n
		if err != nil {
			return users, articles, fmt.Errorf("failed to purge user %s: %w", id, err)
		}
		users++
	}
	return users, articles, nil
}

// purgeUser removes one deleted user and everything they own, returning how
// many articles went.
//
// Folder, Feed and Article do not cascade from the user, so they go here,
// children first. What does cascade -- sessions, preferences, mute rules,
// retrieval caches -- goes with the user row or with their feeds.
func (crdb *Crdb) purgeUser(id models.UserId) (int64, error) {
	// Each batch reads the next IDs in order from where the last one stopped,
	// then deletes exactly those. Deleting whatever comes first in the user's
	// range instead would make every batch step over the rows every earlier
	// batch deleted, which stay behind as deletion markers until the database
	// collects them, so the batches would slow as the purge went on.
	var articles int64
	var after int64 = -1
	for {
		rows, err := crdb.db.Query(`SELECT id FROM Article WHERE userid = $1 AND id > $2 ORDER BY id LIMIT $3`,
			id, after, purgeBatchSize)
		if err != nil {
			return articles, fmt.Errorf("failed to list articles: %w", err)
		}
		ids := make([]int64, 0, purgeBatchSize)
		for rows.Next() {
			var a int64
			if err = rows.Scan(&a); err != nil {
				closeSilent(rows)
				return articles, err
			}
			ids = append(ids, a)
		}
		closeSilent(rows)
		if err = rows.Err(); err != nil {
			return articles, fmt.Errorf("failed to list articles: %w", err)
		}
		if len(ids) == 0 {
			break
		}
		after = ids[len(ids)-1]

		res, err := crdb.db.Exec(`DELETE FROM Article WHERE userid = $1 AND id = ANY($2)`, id, pq.Array(ids))
		if err != nil {
			return articles, fmt.Errorf("failed to delete articles: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return articles, err
		}
		articles += n
		if len(ids) < purgeBatchSize {
			break
		}
	}

	for _, query := range []string{
		`DELETE FROM Feed WHERE userid = $1`,
		`DELETE FROM FolderChildren WHERE userid = $1`,
		`DELETE FROM Folder WHERE userid = $1`,
		`DELETE FROM UserTable WHERE id = $1 AND deleted IS NOT NULL`,
	} {
		if _, err := crdb.db.Exec(query, id); err != nil {
			return articles, fmt.Errorf("failed to run %q: %w", query, err)
		}
	}
	return articles, nil
}

// GetUserSummaries returns every user, ordered by username, with counts of
// what each holds.
//
// Each count is its own grouped query rather than a join across all of them,
// which would multiply rows between the tables before counting them.
func (crdb *Crdb) GetUserSummaries() ([]models.UserSummary, error) {
	defer logElapsedTime(time.Now(), "GetUserSummaries")

	rows, err := crdb.db.Query(`SELECT id, username, deleted FROM UserTable ORDER BY username`)
	if err != nil {
		return nil, err
	}
	var summaries []models.UserSummary
	byId := map[models.UserId]*models.UserSummary{}
	for rows.Next() {
		var s models.UserSummary
		var deleted sql.NullTime
		if err = rows.Scan(&s.User.UserId, &s.User.Username, &deleted); err != nil {
			closeSilent(rows)
			return nil, err
		}
		s.Deleted = deleted.Time
		summaries = append(summaries, s)
	}
	closeSilent(rows)
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for i := range summaries {
		byId[summaries[i].User.UserId] = &summaries[i]
	}

	counts := []struct {
		query  string
		args   []any
		fields func(*models.UserSummary) []*int64
	}{
		{
			`SELECT userid, count(*) FROM Feed WHERE deleted IS NULL GROUP BY userid`, nil,
			func(s *models.UserSummary) []*int64 { return []*int64{&s.Feeds} },
		},
		{
			`SELECT userid, count(*) FROM Folder WHERE name != $1 GROUP BY userid`,
			[]any{models.RootFolder},
			func(s *models.UserSummary) []*int64 { return []*int64{&s.Folders} },
		},
		{
			`SELECT userid, count(*), count(*) FILTER (WHERE NOT read) FROM Article
			 WHERE feed NOT IN (SELECT id FROM Feed WHERE deleted IS NOT NULL) GROUP BY userid`, nil,
			func(s *models.UserSummary) []*int64 { return []*int64{&s.Articles, &s.Unread} },
		},
		{
			`SELECT userid, count(*) FROM Session WHERE lastseen > $1 GROUP BY userid`,
			[]any{SessionExpiryCutoff()},
			func(s *models.UserSummary) []*int64 { return []*int64{&s.Sessions} },
		},
	}
	for _, c := range counts {
		if err = crdb.scanUserCounts(c.query, c.args, byId, c.fields); err != nil {
			return nil, err
		}
	}
	return summaries, nil
}

// scanUserCounts runs a query whose rows are a user ID followed by counts, and
// stores each row's counts in the fields of that user's summary.
func (crdb *Crdb) scanUserCounts(query string, args []any, byId map[models.UserId]*models.UserSummary,
	fields func(*models.UserSummary) []*int64) error {
	rows, err := crdb.db.Query(query, args...)
	if err != nil {
		return err
	}
	defer closeSilent(rows)

	n := len(fields(&models.UserSummary{}))
	for rows.Next() {
		var id models.UserId
		vals := make([]int64, n)
		dest := []any{&id}
		for i := range vals {
			dest = append(dest, &vals[i])
		}
		if err = rows.Scan(dest...); err != nil {
			return err
		}
		s, ok := byId[id]
		if !ok {
			// A user added after the users were read; left for the next listing.
			continue
		}
		for i, f := range fields(s) {
			*f = vals[i]
		}
	}
	return rows.Err()
}

// GetAllUsers returns a list of all models.User objects.
func (crdb *Crdb) GetAllUsers() ([]models.User, error) {
	defer logElapsedTime(time.Now(), "GetAllUsers")

	var users []models.User

	query := `SELECT id, username, key FROM UserTable WHERE deleted IS NULL`
	rows, err := crdb.db.Query(query)
	defer closeSilent(rows)

	if err != nil {
		return users, err
	}

	for rows.Next() {
		u := models.User{}
		if err = rows.Scan(&u.UserId, &u.Username, &u.Key); err != nil {
			return users, err
		}
		users = append(users, u)
	}

	return users, err
}

// GetUserByKey returns a user identified by the given key.
func (crdb *Crdb) GetUserByKey(key models.Secret) (models.User, error) {
	defer logElapsedTime(time.Now(), "GetUserByKey")

	var u models.User

	query := `SELECT id, username, key, hashpass FROM UserTable WHERE key = $1 AND deleted IS NULL`
	err := crdb.db.QueryRow(query, key).Scan(&u.UserId, &u.Username, &u.Key, &u.HashPass)

	if !u.Valid() {
		return models.User{}, errors.New("could not find user")
	}

	return u, err
}

// GetUserByUsername returns a user identified by the given username.
func (crdb *Crdb) GetUserByUsername(username string) (models.User, error) {
	defer logElapsedTime(time.Now(), "GetUserByUsername")

	var u models.User

	query := `SELECT id, username, key, hashpass FROM UserTable WHERE username = $1 AND deleted IS NULL`
	err := crdb.db.QueryRow(query, username).Scan(&u.UserId, &u.Username, &u.Key, &u.HashPass)

	if !u.Valid() {
		return models.User{}, errors.New("could not find user")
	}
	return u, err
}

// UpdateUserCredentials replaces the stored password hash and derived key for a
// user.
//
// Both move together on purpose. The key is derived from the password, so
// leaving it behind would mean the old password still opened the Fever API and
// the web cookie, and the change would not be the revocation it looks like.
func (crdb *Crdb) UpdateUserCredentials(u models.User, hashPass models.Secret, key models.Secret) error {
	defer logElapsedTime(time.Now(), "UpdateUserCredentials")

	query := `UPDATE UserTable SET hashpass = $1, key = $2 WHERE id = $3`
	res, err := crdb.db.Exec(query, hashPass, key, u.UserId)
	if err != nil {
		return err
	}

	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("could not find user")
	}
	return nil
}

/*******************************************************************************
 * Sessions
 ******************************************************************************/

// CreateSession establishes a new session for the given user and returns its
// bearer token. The token is returned here and nowhere else: only its digest is
// stored, so it cannot be recovered afterwards.
func (crdb *Crdb) CreateSession(u models.User, scheme models.AuthScheme, userAgent string) (models.Secret, error) {
	defer logElapsedTime(time.Now(), "CreateSession")

	token, err := newSessionToken()
	if err != nil {
		return "", err
	}

	query := `
		INSERT INTO Session (tokenhash, userid, scheme, useragent)
		VALUES ($1, $2, $3, $4)`
	if _, err = crdb.db.Exec(query, hashSessionToken(token), u.UserId, string(scheme), userAgent); err != nil {
		return "", err
	}

	return token, nil
}

// LookupSession resolves a bearer token to its session and the user it belongs
// to. Tokens that do not exist and sessions that have gone idle past the expiry
// window are both reported as an error, so a caller cannot distinguish them.
//
// This also advances the session's last-seen time, which is what makes expiry
// slide. That write is rate-limited: authenticating is a read on the hot path
// and every request would otherwise turn it into a write.
func (crdb *Crdb) LookupSession(token models.Secret) (models.User, models.Session, error) {
	defer logElapsedTime(time.Now(), "LookupSession")

	var (
		s models.Session
		u models.User
	)

	hash := hashSessionToken(token)
	var scheme string
	query := `
		SELECT s.id, s.userid, s.scheme, s.created, s.lastseen, s.useragent,
		       u.username, u.key, u.hashpass
		FROM Session s JOIN UserTable u ON u.id = s.userid
		WHERE s.tokenhash = $1 AND s.lastseen > $2 AND u.deleted IS NULL`
	err := crdb.db.QueryRow(query, hash, SessionExpiryCutoff()).Scan(
		&s.SessionId, &s.UserId, &scheme, &s.Created, &s.LastSeen, &s.UserAgent,
		&u.Username, &u.Key, &u.HashPass)
	if err != nil {
		return models.User{}, models.Session{}, errors.New("no such session")
	}
	u.UserId = s.UserId

	// Parsed rather than converted, so that a scheme this build does not know
	// how to issue does not authenticate anyone.
	if s.Scheme, err = models.ParseAuthScheme(scheme); err != nil {
		log.Warningf("Session %s carries an unusable scheme: %s", s.SessionId, err)
		return models.User{}, models.Session{}, errors.New("no such session")
	}

	if !s.Valid() || !u.Valid() {
		return models.User{}, models.Session{}, errors.New("no such session")
	}

	if time.Since(s.LastSeen) > *sessionTouchInterval {
		if err = crdb.touchSession(hash); err != nil {
			// The session is still good; only the expiry slide was lost, and
			// the next request will try again.
			log.Warningf("Failed to record use of session %s: %s", s.SessionId, err)
		}
	}

	return u, s, nil
}

func (crdb *Crdb) touchSession(hash []byte) error {
	query := `UPDATE Session SET lastseen = now() WHERE tokenhash = $1`
	_, err := crdb.db.Exec(query, hash)
	return err
}

// GetSessionsForUser returns all unexpired sessions belonging to the given
// user, most recently used first.
func (crdb *Crdb) GetSessionsForUser(u models.User) ([]models.Session, error) {
	defer logElapsedTime(time.Now(), "GetSessionsForUser")

	var sessions []models.Session

	query := `
		SELECT id, userid, scheme, created, lastseen, useragent
		FROM Session
		WHERE userid = $1 AND lastseen > $2
		ORDER BY lastseen DESC`
	rows, err := crdb.db.Query(query, u.UserId, SessionExpiryCutoff())
	defer closeSilent(rows)

	if err != nil {
		return sessions, err
	}

	for rows.Next() {
		s := models.Session{}
		var scheme string
		if err = rows.Scan(&s.SessionId, &s.UserId, &scheme, &s.Created, &s.LastSeen, &s.UserAgent); err != nil {
			return sessions, err
		}
		// A listing exists to be acted on, so an unrecognized scheme is shown
		// rather than hidden: it is still a session someone may want revoked.
		if s.Scheme, err = models.ParseAuthScheme(scheme); err != nil {
			log.Warningf("Session %s carries an unusable scheme: %s", s.SessionId, err)
			s.Scheme = ""
		}
		sessions = append(sessions, s)
	}

	return sessions, rows.Err()
}

// DeleteSessionForUser revokes a single session. The user is part of the
// predicate so that knowing a session ID is not by itself enough to revoke it.
func (crdb *Crdb) DeleteSessionForUser(u models.User, id models.SessionId) (int64, error) {
	defer logElapsedTime(time.Now(), "DeleteSessionForUser")

	query := `DELETE FROM Session WHERE id = $1 AND userid = $2`
	res, err := crdb.db.Exec(query, id, u.UserId)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteSessionsForUser revokes every session belonging to the given user.
func (crdb *Crdb) DeleteSessionsForUser(u models.User) (int64, error) {
	defer logElapsedTime(time.Now(), "DeleteSessionsForUser")

	query := `DELETE FROM Session WHERE userid = $1`
	res, err := crdb.db.Exec(query, u.UserId)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteExpiredSessions removes sessions last used before the given time.
// Expiry is already enforced on lookup, so this only reclaims rows.
func (crdb *Crdb) DeleteExpiredSessions(before time.Time) (int64, error) {
	defer logElapsedTime(time.Now(), "DeleteExpiredSessions")

	query := `DELETE FROM Session WHERE lastseen <= $1`
	res, err := crdb.db.Exec(query, before)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

/*******************************************************************************
 * User preferences
 ******************************************************************************/

// GetMuteWordsForUser returns a list of mute words for the given user.
func (crdb *Crdb) GetMuteWordsForUser(u models.User) ([]string, error) {
	defer logElapsedTime(time.Now(), "GetMuteWordsForUser")

	var words pq.StringArray

	query := `SELECT mute_words FROM UserPrefs WHERE userid = $1`
	err := crdb.db.QueryRow(query, u.UserId).Scan(&words)

	return words, err
}

// UpdateMuteWordsForUser updates the mute words for a given user with the
// provided mute words, maintaining a sorted order.
func (crdb *Crdb) UpdateMuteWordsForUser(u models.User, words []string) error {
	defer logElapsedTime(time.Now(), "UpdateMuteWordsForUser")

	query := `
		INSERT INTO UserPrefs (userid, mute_words)
		VALUES ($1, $2)
		ON CONFLICT (userid) DO UPDATE
		SET mute_words = (
			SELECT array_agg(word ORDER BY word) 
			FROM (
				SELECT DISTINCT unnest(array_cat(UserPrefs.mute_words, $2::STRING[])) AS word
			) AS unique_words
		)
	`
	_, err := crdb.db.Exec(query, u.UserId, pq.Array(words))

	return err
}

// DeleteMuteWordsForUser deletes the mute words for a given user, maintaining
// the sorted order.
func (crdb *Crdb) DeleteMuteWordsForUser(u models.User, words []string) error {
	defer logElapsedTime(time.Now(), "DeleteMuteWordsForUser")

	query := `
		UPDATE UserPrefs
		SET mute_words = (
			SELECT array_agg(word ORDER BY word)
			FROM (
				SELECT DISTINCT unnest(mute_words) AS word
				EXCEPT
				SELECT unnest($2::STRING[])
			) AS filtered_words
		)
		WHERE userid = $1
	`
	_, err := crdb.db.Exec(query, u.UserId, pq.Array(words))

	return err
}

// GetUnmuteFeedsForUser returns a list of unmuted feed IDs for the given user.
func (crdb *Crdb) GetUnmuteFeedsForUser(u models.User) ([]models.FeedId, error) {
	defer logElapsedTime(time.Now(), "GetUnmuteFeedsForUser")

	var feedIds []models.FeedId

	query := `SELECT feedid FROM UserUnmuteFeeds WHERE userid = $1`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)
	if err != nil {
		return feedIds, err
	}

	for rows.Next() {
		var feedId models.FeedId
		if err = rows.Scan(&feedId); err != nil {
			return feedIds, err
		}
		feedIds = append(feedIds, feedId)
	}
	return feedIds, err
}

// UpdateUnmuteFeedsForUser inserts unmute feed IDs for the given user.
func (crdb *Crdb) UpdateUnmuteFeedsForUser(u models.User, feedIds []models.FeedId) error {
	defer logElapsedTime(time.Now(), "UpdateUnmuteFeedsForUser")

	for _, feedId := range feedIds {
		query := `INSERT INTO UserUnmuteFeeds(userid, feedid) VALUES ($1, $2) ON CONFLICT DO NOTHING`
		_, err := crdb.db.Exec(query, u.UserId, feedId)
		if err != nil {
			return err
		}
	}
	return nil
}

// DeleteUnmuteFeedsForUser deletes unmute feed IDs for a given user.
func (crdb *Crdb) DeleteUnmuteFeedsForUser(u models.User, feedIds []models.FeedId) error {
	defer logElapsedTime(time.Now(), "DeleteUnmuteFeedsForUser")

	if len(feedIds) == 0 {
		return nil
	}

	query := `DELETE FROM UserUnmuteFeeds WHERE userid = $1 AND feedid = ANY($2)`

	_, err := crdb.db.Exec(query, u.UserId, pq.Array(int64s(feedIds)))

	return err

}

// GetFeedMuteRegexesForUser returns all feed mute regexes for a given user.
func (crdb *Crdb) GetFeedMuteRegexesForUser(u models.User) (map[models.FeedId][]string, error) {
	defer logElapsedTime(time.Now(), "GetFeedMuteRegexesForUser")

	ret := make(map[models.FeedId][]string)

	query := `SELECT feedid, regex FROM UserFeedMuteRegexes WHERE userid = $1`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		var feedId models.FeedId
		var regex string
		if err = rows.Scan(&feedId, &regex); err != nil {
			return nil, err
		}
		ret[feedId] = append(ret[feedId], regex)
	}

	return ret, err
}

// GetMuteRegexesForFeedForUser returns the mute regexes for a specific user and feed.
func (crdb *Crdb) GetMuteRegexesForFeedForUser(u models.User, feedId models.FeedId) ([]string, error) {
	defer logElapsedTime(time.Now(), "GetMuteRegexesForFeedForUser")

	var regexes []string

	query := `SELECT regex FROM UserFeedMuteRegexes WHERE userid = $1 AND feedid = $2`
	rows, err := crdb.db.Query(query, u.UserId, feedId)
	defer closeSilent(rows)
	if err != nil {
		return nil, err
	}

	for rows.Next() {
		var regex string
		if err = rows.Scan(&regex); err != nil {
			return nil, err
		}
		regexes = append(regexes, regex)
	}

	return regexes, err
}

// AddMuteRegexForFeedForUser adds a feed mute regex for a given user and feed.
func (crdb *Crdb) AddMuteRegexForFeedForUser(u models.User, feedId models.FeedId, regex string) error {
	defer logElapsedTime(time.Now(), "AddMuteRegexForFeedForUser")

	query := `INSERT INTO UserFeedMuteRegexes (userid, feedid, regex) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`
	_, err := crdb.db.Exec(query, u.UserId, feedId, regex)

	return err
}

// DeleteMuteRegexForFeedForUser deletes a specific feed mute regex for a given user and feed.
func (crdb *Crdb) DeleteMuteRegexForFeedForUser(u models.User, feedId models.FeedId, regex string) error {
	defer logElapsedTime(time.Now(), "DeleteMuteRegexForFeedForUser")

	query := `DELETE FROM UserFeedMuteRegexes WHERE userid = $1 AND feedid = $2 AND regex = $3`
	_, err := crdb.db.Exec(query, u.UserId, feedId, regex)

	return err
}

/*******************************************************************************
 * Retrieval cache
 ******************************************************************************/

// GetActiveFeedKeys retrieves the keys of all feeds that still have a row,
// including those unsubscribed from and awaiting garbage collection. A feed
// can be restored until then, and it should come back remembering what it had
// already fetched.
func (crdb *Crdb) GetActiveFeedKeys() (map[UserFeedKey]bool, error) {
	defer logElapsedTime(time.Now(), "GetActiveFeedKeys")
	return crdb.feedKeys(`SELECT userid, id FROM Feed`)
}

// GetLiveFeedKeys retrieves the keys of every feed any user is subscribed to.
func (crdb *Crdb) GetLiveFeedKeys() (map[UserFeedKey]bool, error) {
	defer logElapsedTime(time.Now(), "GetLiveFeedKeys")
	return crdb.feedKeys(`SELECT userid, id FROM Feed WHERE deleted IS NULL`)
}

func (crdb *Crdb) feedKeys(query string) (map[UserFeedKey]bool, error) {
	rows, err := crdb.db.Query(query)
	defer closeSilent(rows)

	if err != nil {
		return nil, err
	}

	ret := map[UserFeedKey]bool{}

	for rows.Next() {
		var userID models.UserId
		var feedID models.FeedId
		if err = rows.Scan(&userID, &feedID); err != nil {
			return nil, err
		}
		ret[UserFeedKey{UserID: userID, FeedID: feedID}] = true
	}

	if rows.Err() != nil {
		return nil, rows.Err()
	}

	return ret, nil
}

// GetAllRetrievalCaches retrieves the cache for all feeds.
func (crdb *Crdb) GetAllRetrievalCaches() (map[UserFeedKey]string, error) {
	defer logElapsedTime(time.Now(), "GetAllRetrievalCaches")

	query := `SELECT userid, feedid, cache FROM RetrievalCache`
	rows, err := crdb.db.Query(query)
	defer closeSilent(rows)

	if err != nil {
		return nil, err
	}

	ret := map[UserFeedKey]string{}

	for rows.Next() {
		var userID models.UserId
		var feedID models.FeedId
		var cache string
		if err = rows.Scan(&userID, &feedID, &cache); err != nil {
			return nil, err
		}
		ret[UserFeedKey{UserID: userID, FeedID: feedID}] = cache
	}

	if rows.Err() != nil {
		return nil, rows.Err()
	}

	return ret, nil
}

// PersistAllRetrievalCaches writes the retrieval caches for all feeds.
func (crdb *Crdb) PersistAllRetrievalCaches(entries map[UserFeedKey][]byte) error {
	defer logElapsedTime(time.Now(), "PersistAllRetrievalCaches")

	ctx, cancel := context.WithTimeout(context.Background(), maxOperationTime)
	defer cancel()
	tx, err := crdb.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer rollbackSilent(tx)

	query := `UPSERT INTO RetrievalCache (userid, feedid, cache) VALUES ($1, $2, $3)`
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return fmt.Errorf("failed to prepare statement: %w", err)
	}

	for key, cache := range entries {
		// TODO: Change to BYTE type for this column instead of string encoding
		encodedCache := base64.StdEncoding.EncodeToString(cache)
		_, err = stmt.ExecContext(ctx, key.UserID, key.FeedID, encodedCache)
		if err != nil {
			return fmt.Errorf("failed to execute statement: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}

	return nil
}

/*******************************************************************************
 * Content insertion
 ******************************************************************************/

// ErrFeedGone reports a write into a feed that is not live: unsubscribed from,
// or removed outright. A fetch that was already running when that happened is
// the ordinary way to get it, and such a fetch should stop rather than retry.
var ErrFeedGone = errors.New("feed is not subscribed")

// maxArticleBatchRows and maxArticleBatchBytes bound one statement inserting
// articles. Content dominates an article's size, and a statement larger than
// the server accepts in one message is refused outright, so a batch is split
// by size as well as by count.
const (
	maxArticleBatchRows  = 100
	maxArticleBatchBytes = 4 << 20
)

// InsertArticlesForUser inserts articles into one feed, returning how many
// were new; one already stored under the same hash is left as it is. It
// reports ErrFeedGone if the feed is not live.
//
// The articles are written in as few statements as their size allows, each
// atomic on its own: if one fails, those before it are stored and it and
// those after it are not.
func (crdb *Crdb) InsertArticlesForUser(u models.User, feedID models.FeedId, articles []models.Article) (int, error) {
	defer logElapsedTime(time.Now(), "InsertArticlesForUser")

	inserted := 0
	for start := 0; start < len(articles); {
		end, size := start, 0
		for end < len(articles) && end-start < maxArticleBatchRows {
			size += articleBytes(articles[end])
			if end > start && size > maxArticleBatchBytes {
				break
			}
			end++
		}
		n, err := crdb.insertArticleBatch(u, feedID, articles[start:end])
		inserted += n
		if err != nil {
			return inserted, err
		}
		start = end
	}
	return inserted, nil
}

func articleBytes(a models.Article) int {
	return len(a.Title) + len(a.Summary) + len(a.Content) + len(a.Parsed) + len(a.Link)
}

// insertArticleBatch inserts articles in one statement. They are passed as
// one array per column, so the statement is the same whatever the count.
func (crdb *Crdb) insertArticleBatch(u models.User, feedID models.FeedId, articles []models.Article) (int, error) {
	n := len(articles)
	hashes, titles, summaries := make([]string, n), make([]string, n), make([]string, n)
	contents, parsed, links := make([]string, n), make([]string, n), make([]string, n)
	reads, saved := make([]bool, n), make([]bool, n)
	// As text, which the array encoding carries without loss and the
	// statement casts back.
	dates, retrieved := make([]string, n), make([]string, n)
	for i, a := range articles {
		hashes[i], titles[i], summaries[i] = a.Hash(), a.Title, a.Summary
		contents[i], parsed[i], links[i] = a.Content, a.Parsed, a.Link
		reads[i], saved[i] = a.Read, a.Saved
		dates[i], retrieved[i] = a.Date.Format(time.RFC3339Nano), a.Retrieved.Format(time.RFC3339Nano)
	}

	query := `
		WITH live AS (
			SELECT 1 FROM Feed WHERE userid = $1 AND id = $2 AND deleted IS NULL
		), inserted AS (
			INSERT INTO Article (userid, feed, hash, title, summary, content, parsed, link, read, saved, date, retrieved)
			SELECT $1::UUID, $2::INT8, v.hash, v.title, v.summary, v.content, v.parsed,
			       v.link, v.read, v.saved, v.date, v.retrieved
			FROM live, unnest($3::STRING[], $4::STRING[], $5::STRING[], $6::STRING[], $7::STRING[],
			                  $8::STRING[], $9::BOOL[], $10::BOOL[], $11::TIMESTAMPTZ[], $12::TIMESTAMPTZ[])
			     AS v (hash, title, summary, content, parsed, link, read, saved, date, retrieved)
			ON CONFLICT (userid, feed, hash) DO NOTHING
			RETURNING id
		)
		SELECT (SELECT count(*) FROM live), (SELECT count(*) FROM inserted)
	`
	var live, inserted int
	err := crdb.db.QueryRow(query, u.UserId, feedID,
		pq.Array(hashes), pq.Array(titles), pq.Array(summaries), pq.Array(contents), pq.Array(parsed),
		pq.Array(links), pq.Array(reads), pq.Array(saved), pq.Array(dates), pq.Array(retrieved),
	).Scan(&live, &inserted)
	if err != nil {
		return 0, fmt.Errorf("failed to insert %d articles: %w", n, err)
	}

	if live == 0 {
		return 0, ErrFeedGone
	}
	if inserted < n {
		log.V(2).Infof("Skipped %d articles already stored for feed %d", n-inserted, feedID)
	}
	return inserted, nil
}

// InsertFaviconForUser inserts the given favicon and associated metadata into
// the database.
func (crdb *Crdb) InsertFaviconForUser(u models.User, feedId models.FeedId, mime string, img []byte) error {
	defer logElapsedTime(time.Now(), "InsertFaviconForUser")

	// TODO: Consider wrapping this into a Favicon model type.
	// Convert to a base64 encoded string before inserting
	h := base64.StdEncoding.EncodeToString(img)

	query := `
		UPDATE Feed
		SET favicon = $1, mime = $2
		WHERE userid = $3 AND id = $4 AND deleted IS NULL
	`
	result, err := crdb.db.Exec(query, h, mime, u.UserId, feedId)
	if err != nil {
		return fmt.Errorf("failed to update favicon: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("failed to get rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return ErrFeedGone
	}

	return nil
}

// InsertFeedForUser inserts a new feed into the database. If `folderId` is 0,
// the feed is assumed to be a top-level entry. Otherwise, the feed will be
// nested under the folder with that ID. If the root folder does not exist,
// returns -1 as the feed ID.
//
// A feed that collides with one the user unsubscribed from is that feed
// restored, rather than a live ID for a row every read leaves out.
func (crdb *Crdb) InsertFeedForUser(u models.User, f models.Feed, folderId models.FolderId) (models.FeedId, error) {
	defer logElapsedTime(time.Now(), "InsertFeedForUser")

	var feedID models.FeedId

	// If the feed is assumed to be a top-level entry, determine the ID of the
	// root folder that it actually is under.
	if folderId == 0 {
		root, err := crdb.GetRootFolderForUser(u)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return -1, fmt.Errorf("root folder (%s) not found for user %s", models.RootFolder, u.UserId)
			}
			return -1, fmt.Errorf("failed to get root folder ID: %w", err)
		}
		folderId = root.ID
	}

	query := `
		INSERT INTO Feed(userid, folder, hash, title, description, url, link)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT(userid, hash) DO UPDATE SET
			folder = excluded.folder,
			title = excluded.title,
			description = excluded.description,
			url = excluded.url,
			link = excluded.link,
			deleted = NULL
		RETURNING id
	`
	err := crdb.db.QueryRow(query, u.UserId, folderId, f.Hash(), f.Title, f.Description, f.URL, f.Link).Scan(&feedID)
	return feedID, err
}

// InsertFolderForUser inserts a new folder into the database, nested under the
// folder with ID `parentId`. A `parentId` of 0 files it under the root folder,
// or, for the root folder itself, under nothing. On error, -1 is returned for
// the folder ID.
func (crdb *Crdb) InsertFolderForUser(u models.User, f models.Folder, parentId models.FolderId) (models.FolderId, error) {
	defer logElapsedTime(time.Now(), "InsertFolderForUser")

	errFolderId := models.FolderId(-1)

	// Checked here rather than at each caller, so that no path to creating a
	// folder can miss it: feeds arrive from OPML files, the admin service and
	// clients, and they all land on this method.
	if err := models.ValidateFolderName(f.Name); err != nil {
		return errFolderId, err
	}

	// Retried, since creating two folders at once for one user conflicts: each
	// reads the user's folder links to see whether its own folder is filed.
	var folderID models.FolderId
	err := crdb.inTx(func(ctx context.Context, tx *sql.Tx) error {
		query := `
			INSERT INTO Folder(userid, name) VALUES($1, $2)
			ON CONFLICT(userid, name) DO UPDATE SET name = excluded.name
			RETURNING id
		`
		if err := tx.QueryRowContext(ctx, query, u.UserId, f.Name).Scan(&folderID); err != nil {
			return fmt.Errorf("failed to insert folder: %w", err)
		}

		switch {
		case parentId != 0:
			query = `
				INSERT INTO FolderChildren(userid, parent, child)
				VALUES($1, $2, $3)
				ON CONFLICT (userid, parent, child) DO NOTHING
			`
			if _, err := tx.ExecContext(ctx, query, u.UserId, parentId, folderID); err != nil {
				return fmt.Errorf("failed to insert into FolderChildren: %w", err)
			}
		case f.Name != models.RootFolder:
			// Filed under the root, which is where a folder given no parent
			// belongs. Unlinked, it would still hold feeds and still be listed
			// to clients, but anything walking the hierarchy from the root --
			// OPML export -- would pass over it and every feed in it. A folder
			// the insert merged into keeps whatever parent it already has.
			query = `
				INSERT INTO FolderChildren(userid, parent, child)
				SELECT userid, id, $2 FROM Folder
				WHERE userid = $1 AND name = $3
				AND NOT EXISTS (SELECT 1 FROM FolderChildren WHERE userid = $1 AND child = $2)
				ON CONFLICT (userid, parent, child) DO NOTHING
			`
			if _, err := tx.ExecContext(ctx, query, u.UserId, folderID, models.RootFolder); err != nil {
				return fmt.Errorf("failed to file folder under the root: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return errFolderId, err
	}
	return folderID, nil
}

/*******************************************************************************
 * Content deletion
 ******************************************************************************/

// DeleteArticlesForUser deletes all articles earlier than the given timestamp
// and returns the number deleted. On error, -1 is returned for the number of
// articles deleted. Only articles that are read and not saved are deleted.
func (crdb *Crdb) DeleteArticlesForUser(u models.User, minTimestamp time.Time) (int64, error) {
	defer logElapsedTime(time.Now(), "DeleteArticlesForUser")

	query := `
		DELETE FROM Article 
		WHERE userid = $1 
		  AND read
		  AND not saved
		  AND (retrieved IS NULL OR retrieved < $2)
	`
	result, err := crdb.db.Exec(query, u.UserId, minTimestamp)
	if err != nil {
		return -1, fmt.Errorf("failed to delete articles: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return -1, fmt.Errorf("failed to get rows affected: %w", err)
	}

	return rowsAffected, nil
}

// DeleteArticlesByIdForUser deletes articles in the given list of IDs for the given user.
func (crdb *Crdb) DeleteArticlesByIdForUser(u models.User, ids []models.ArticleId) error {
	defer logElapsedTime(time.Now(), "DeleteArticlesByIdForUser")

	query := `DELETE FROM Article WHERE userid = $1 AND id = ANY($2)`
	_, err := crdb.db.Exec(query, u.UserId, pq.Array(int64s(ids)))
	return err
}

// TombstoneFeedForUser unsubscribes the user from a feed, reporting a feed that
// is not theirs, or is already unsubscribed from, as sql.ErrNoRows.
//
// The feed is marked rather than deleted. Deleting it means deleting every
// article it holds, which the request would otherwise wait on, and a fetch
// already in flight would be racing the delete. Marked, the feed and its
// articles drop out of every read a client can make, the fetcher's writes into
// it do nothing, and the garbage collector removes it on its next run.
func (crdb *Crdb) TombstoneFeedForUser(u models.User, feedId models.FeedId) error {
	defer logElapsedTime(time.Now(), "TombstoneFeedForUser")

	query := `UPDATE Feed SET deleted = now() WHERE userid = $1 AND id = $2 AND deleted IS NULL`
	res, err := crdb.db.Exec(query, u.UserId, feedId)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// RestoreFeedByUrlForUser resubscribes the user to a feed with the given URL
// that they unsubscribed from and the garbage collector has not yet removed,
// returning it with the articles it had. A URL with no such feed is reported
// as sql.ErrNoRows.
func (crdb *Crdb) RestoreFeedByUrlForUser(u models.User, url string) (models.Feed, error) {
	defer logElapsedTime(time.Now(), "RestoreFeedByUrlForUser")

	var f models.Feed
	query := `
		UPDATE Feed SET deleted = NULL
		WHERE userid = $1 AND id = (
			SELECT id FROM Feed
			WHERE userid = $1 AND url = $2 AND deleted IS NOT NULL
			ORDER BY id
			LIMIT 1
		)
		RETURNING id, folder, title, description, url, link, latest, estimated_refresh_interval, titleoverridden
	`
	err := crdb.db.QueryRow(query, u.UserId, url).Scan(
		&f.ID, &f.FolderID, &f.Title, &f.Description, &f.URL, &f.Link, &f.Latest,
		&f.EstimatedRefreshInterval, &f.TitleOverridden)
	if err != nil {
		return models.Feed{}, err
	}
	return f, nil
}

// PurgeDeletedFeeds removes every feed unsubscribed from before the given time,
// along with its articles, returning how many of each were removed.
//
// One transaction and one cutoff, so that a feed unsubscribed from while this
// runs is either removed whole or left whole: never its row without its
// articles, which the foreign key would refuse anyway.
func (crdb *Crdb) PurgeDeletedFeeds(before time.Time) (int64, int64, error) {
	defer logElapsedTime(time.Now(), "PurgeDeletedFeeds")

	ctx, cancel := context.WithTimeout(context.Background(), maxOperationTime)
	defer cancel()
	tx, err := crdb.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer rollbackSilent(tx)

	// Article's foreign key to Feed has no ON DELETE, so the articles go first.
	query := `
		DELETE FROM Article
		WHERE (userid, feed) IN (SELECT userid, id FROM Feed WHERE deleted < $1)
	`
	res, err := tx.ExecContext(ctx, query, before)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to delete articles: %w", err)
	}
	articles, err := res.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count deleted articles: %w", err)
	}

	res, err = tx.ExecContext(ctx, `DELETE FROM Feed WHERE deleted < $1`, before)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to delete feeds: %w", err)
	}
	feeds, err := res.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("failed to count deleted feeds: %w", err)
	}

	if err = tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("failed to commit transaction: %w", err)
	}
	return feeds, articles, nil
}

// ErrRootFolder reports an attempt to remove the root folder. It is where a
// feed goes when it is filed nowhere else, so every user has to have one.
var ErrRootFolder = errors.New("the root folder cannot be removed")

// DeleteFolderForUser removes one of the user's folders and returns how many
// feeds it held. A folder that is not theirs is reported as sql.ErrNoRows.
//
// The feeds in it move to the root folder rather than going with it: removing
// a way of filing feeds is not a request to unsubscribe from them. A folder
// nested inside it moves up to the root in the same way.
//
// One transaction, so that a failure part-way leaves the folder as it was
// rather than half emptied, and retried, since it reads and rewrites the user's
// folder links and feeds, which anything else changing their folders conflicts
// with.
func (crdb *Crdb) DeleteFolderForUser(u models.User, folderId models.FolderId) (int64, error) {
	defer logElapsedTime(time.Now(), "DeleteFolderForUser")

	var moved int64
	err := crdb.inTx(func(ctx context.Context, tx *sql.Tx) error {
		var name string
		query := `SELECT name FROM Folder WHERE userid = $1 AND id = $2`
		if err := tx.QueryRowContext(ctx, query, u.UserId, folderId).Scan(&name); err != nil {
			return err
		}
		if name == models.RootFolder {
			return ErrRootFolder
		}

		var rootId models.FolderId
		query = `SELECT id FROM Folder WHERE userid = $1 AND name = $2`
		if err := tx.QueryRowContext(ctx, query, u.UserId, models.RootFolder).Scan(&rootId); err != nil {
			return fmt.Errorf("failed to find the root folder: %w", err)
		}

		// Feeds unsubscribed from move too, since the folder is going, but are
		// not counted: they are not feeds the user would say the folder held.
		query = `
			WITH moved AS (
				UPDATE Feed SET folder = $3 WHERE userid = $1 AND folder = $2 RETURNING deleted
			)
			SELECT count(*) FROM moved WHERE deleted IS NULL
		`
		if err := tx.QueryRowContext(ctx, query, u.UserId, folderId, rootId).Scan(&moved); err != nil {
			return fmt.Errorf("failed to move feeds to the root folder: %w", err)
		}

		query = `
			INSERT INTO FolderChildren(userid, parent, child)
			SELECT userid, $3::INT8, child FROM FolderChildren WHERE userid = $1 AND parent = $2
			ON CONFLICT (userid, parent, child) DO NOTHING
		`
		if _, err := tx.ExecContext(ctx, query, u.UserId, folderId, rootId); err != nil {
			return fmt.Errorf("failed to move subfolders to the root folder: %w", err)
		}

		query = `DELETE FROM FolderChildren WHERE userid = $1 AND (parent = $2 OR child = $2)`
		if _, err := tx.ExecContext(ctx, query, u.UserId, folderId); err != nil {
			return fmt.Errorf("failed to unlink folder: %w", err)
		}

		query = `DELETE FROM Folder WHERE userid = $1 AND id = $2`
		if _, err := tx.ExecContext(ctx, query, u.UserId, folderId); err != nil {
			return fmt.Errorf("failed to delete folder: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}

/*******************************************************************************
 * Marking
 ******************************************************************************/

// Every statement that changes an article's read flag also maintains readat, so
// that "what became read since <time>" is answerable. Marking read records the
// current time unless one is already recorded, since re-marking a read article
// — which marking a whole feed or folder does to every article in it — is not a
// new read event. Marking unread clears it, leaving NULL to mean "not read",
// with the one exception of an article read before the column existed.

// MarkArticleForUser sets the mark status of `articleId` to `mark`.
func (crdb *Crdb) MarkArticleForUser(u models.User, articleId models.ArticleId, mark models.MarkAction) error {
	defer logElapsedTime(time.Now(), "MarkArticleForUser")

	markType, value, err := mark.Parse()
	if err != nil {
		return fmt.Errorf("invalid mark action: %+v", mark)
	}

	switch markType {
	case models.MarkTypeRead:
		if value {
			rows, err := crdb.db.Query(
				`UPDATE Article SET read = true, readat = COALESCE(readat, now())
				 WHERE userid = $1 AND id = $2 AND read IS NOT TRUE
				 RETURNING feed`,
				u.UserId, articleId,
			)
			if err != nil {
				return err
			}
			feedCounts, _, err := tallyFeedRows(rows)
			if err != nil {
				return err
			}
			crdb.recordReadingActivity(u.UserId, time.Now(), models.ReadScopeIndividual, models.ReadScopeIndividual, feedCounts)
			return nil
		}
		_, err = crdb.db.Exec(
			`UPDATE Article SET read = false, readat = NULL WHERE userid = $1 AND id = $2`,
			u.UserId, articleId,
		)
		return err
	case models.MarkTypeSaved:
		if value {
			rows, err := crdb.db.Query(
				`UPDATE Article SET saved = true
				 WHERE userid = $1 AND id = $2 AND saved IS NOT TRUE
				 RETURNING feed`,
				u.UserId, articleId,
			)
			if err != nil {
				return err
			}
			feedCounts, _, err := tallyFeedRows(rows)
			if err != nil {
				return err
			}
			crdb.recordReadingActivity(u.UserId, time.Now(), models.ReadScopeSaved, models.ReadScopeSaved, feedCounts)
			return nil
		}
		_, err = crdb.db.Exec(
			`UPDATE Article SET saved = false WHERE userid = $1 AND id = $2`,
			u.UserId, articleId,
		)
		return err
	default:
		return fmt.Errorf("invalid mark type: %+v", mark)
	}
}

// MarkArticlesForUser sets the mark status of every article in `articleIds` to
// `mark` in a single statement. Returns the number of articles whose state was
// changed.
//
// Clients mark in bulk, batching hundreds of IDs into a single request, so
// marking per ID costs that many sequential round trips and leaves a failure
// partway through half-applied.
func (crdb *Crdb) MarkArticlesForUser(u models.User, articleIds []models.ArticleId, mark models.MarkAction) (int64, error) {
	defer logElapsedTime(time.Now(), "MarkArticlesForUser")

	if len(articleIds) == 0 {
		return 0, nil
	}

	markType, value, err := mark.Parse()
	if err != nil {
		return 0, fmt.Errorf("invalid mark action: %+v", mark)
	}

	switch markType {
	case models.MarkTypeRead:
		if value {
			rows, err := crdb.db.Query(
				`UPDATE Article SET read = true, readat = COALESCE(readat, now())
				 WHERE userid = $1 AND id = ANY($2) AND read IS NOT TRUE
				 RETURNING feed`,
				u.UserId, pq.Array(int64s(articleIds)),
			)
			if err != nil {
				return 0, err
			}
			feedCounts, n, err := tallyFeedRows(rows)
			if err != nil {
				return 0, err
			}
			crdb.recordReadingActivity(u.UserId, time.Now(), models.ReadScopeIndividual, models.ReadScopeIndividual, feedCounts)
			return n, nil
		}
		result, err := crdb.db.Exec(
			`UPDATE Article SET read = false, readat = NULL WHERE userid = $1 AND id = ANY($2)`,
			u.UserId, pq.Array(int64s(articleIds)),
		)
		if err != nil {
			return 0, err
		}
		n, _ := result.RowsAffected()
		return n, nil
	case models.MarkTypeSaved:
		if value {
			rows, err := crdb.db.Query(
				`UPDATE Article SET saved = true
				 WHERE userid = $1 AND id = ANY($2) AND saved IS NOT TRUE
				 RETURNING feed`,
				u.UserId, pq.Array(int64s(articleIds)),
			)
			if err != nil {
				return 0, err
			}
			feedCounts, n, err := tallyFeedRows(rows)
			if err != nil {
				return 0, err
			}
			crdb.recordReadingActivity(u.UserId, time.Now(), models.ReadScopeSaved, models.ReadScopeSaved, feedCounts)
			return n, nil
		}
		result, err := crdb.db.Exec(
			`UPDATE Article SET saved = false WHERE userid = $1 AND id = ANY($2)`,
			u.UserId, pq.Array(int64s(articleIds)),
		)
		if err != nil {
			return 0, err
		}
		n, _ := result.RowsAffected()
		return n, nil
	default:
		return 0, fmt.Errorf("invalid mark type: %+v", mark)
	}
}

// MarkFeedForUser sets the mark status of all articles in `feedId` to `mark`.
// Returns the number of articles whose state was changed.
func (crdb *Crdb) MarkFeedForUser(u models.User, feedId models.FeedId, mark models.MarkAction) (int64, error) {
	defer logElapsedTime(time.Now(), "MarkFeedForUser")

	if mark != models.MarkActionRead {
		return 0, fmt.Errorf("feeds can only be marked as read")
	}

	result, err := crdb.db.Exec(
		`UPDATE Article SET read = true, readat = COALESCE(readat, now())
		 WHERE userid = $1 AND feed = $2 AND read IS NOT TRUE`,
		u.UserId, feedId,
	)
	if err != nil {
		return 0, err
	}
	n, _ := result.RowsAffected()
	if n > 0 {
		crdb.recordReadingActivity(
			u.UserId, time.Now(), models.ReadScopeFeed, models.ReadScopeBulk,
			map[models.FeedId]int64{feedId: n},
		)
	}
	return n, nil
}

// MarkFolderForUser sets the mark status of all articles in `folderId` to
// `mark`. An ID of 0 will mark all articles in all folders to the given status.
// Returns the number of articles whose state was changed.
func (crdb *Crdb) MarkFolderForUser(u models.User, folderId models.FolderId, mark models.MarkAction) (int64, error) {
	defer logElapsedTime(time.Now(), "MarkFolderForUser")

	if mark != models.MarkActionRead {
		return 0, fmt.Errorf("folders can only be marked as read")
	}

	// With folderID = 0, mark everything as read.
	if folderId == 0 {
		rows, err := crdb.db.Query(
			`UPDATE Article SET read = true, readat = COALESCE(readat, now())
			 WHERE userid = $1 AND read IS NOT TRUE
			 RETURNING feed`,
			u.UserId,
		)
		if err != nil {
			return 0, fmt.Errorf("failed to update articles for all folders: %w", err)
		}
		feedCounts, n, err := tallyFeedRows(rows)
		if err != nil {
			return 0, err
		}
		crdb.recordReadingActivity(u.UserId, time.Now(), models.ReadScopeFolder, models.ReadScopeBulk, feedCounts)
		return n, nil
	}

	// Enumerate all descendant folders of folderId in a recursive CTE and then
	// mark all articles whose feed is in any of that set of folders (including
	// the original folder itself) in one update. The feeds are picked out
	// first rather than joined, since a join of Article to Feed can read every
	// user's articles.
	query := `
		WITH RECURSIVE RecursiveFolders AS (
			SELECT child
			FROM FolderChildren
			WHERE userid = $1 AND parent = $2
			UNION ALL
			SELECT fc.child
			FROM FolderChildren fc
			INNER JOIN RecursiveFolders rf ON fc.parent = rf.child
			WHERE fc.userid = $1
		)
		UPDATE Article AS a
		SET read = true, readat = COALESCE(readat, now())
		WHERE a.userid = $1
		  AND a.read IS NOT TRUE
		  AND a.feed IN (
			SELECT id FROM Feed
			WHERE userid = $1
			  AND (folder IN (SELECT child FROM RecursiveFolders) OR folder = $2)
		  )
		RETURNING a.feed;
	`
	rows, err := crdb.db.Query(query, u.UserId, folderId)
	if err != nil {
		return 0, fmt.Errorf("failed to update articles for folder %d and its descendants: %w", folderId, err)
	}
	feedCounts, n, err := tallyFeedRows(rows)
	if err != nil {
		return 0, err
	}
	crdb.recordReadingActivity(u.UserId, time.Now(), models.ReadScopeFolder, models.ReadScopeBulk, feedCounts)
	return n, nil
}

/*******************************************************************************
 * Metadata update
 ******************************************************************************/

// UpdateFeedMetadataForUser refreshes a feed's own metadata -- its title,
// description and site link -- with the values in the given models.Feed.
//
// This is what the fetcher writes, and it may be writing from a copy of the
// feed read before the user renamed it. So a title the user set is kept in the
// statement itself, not on the strength of the copy, and the flag recording it
// is left alone; RenameFeedForUser is the only thing that sets either.
func (crdb *Crdb) UpdateFeedMetadataForUser(u models.User, f models.Feed) error {
	defer logElapsedTime(time.Now(), "UpdateFeedMetadataForUser")

	query := `
		UPDATE Feed
		SET hash = CASE WHEN titleoverridden THEN hash ELSE $1 END,
		    title = CASE WHEN titleoverridden THEN title ELSE $2 END,
		    description = $3, link = $4
		WHERE userid = $5 AND id = $6 AND deleted IS NULL
	`
	_, err := crdb.db.Exec(
		query, f.Hash(), f.Title, f.Description, f.Link, u.UserId, f.ID)
	return err
}

// RenameFeedForUser gives a feed the title in the given models.Feed, and marks
// it as the user's own so that refreshing the feed's metadata keeps it.
func (crdb *Crdb) RenameFeedForUser(u models.User, f models.Feed) error {
	defer logElapsedTime(time.Now(), "RenameFeedForUser")

	query := `
		UPDATE Feed
		SET hash = $1, title = $2, titleoverridden = true
		WHERE userid = $3 AND id = $4 AND deleted IS NULL
	`
	_, err := crdb.db.Exec(query, f.Hash(), f.Title, u.UserId, f.ID)
	return err
}

// UpdateLatestTimeForFeedForUser sets the latest retrieval time for the given
// feed to the given timestamp.
func (crdb *Crdb) UpdateLatestTimeForFeedForUser(u models.User, id models.FeedId, latest time.Time) error {
	defer logElapsedTime(time.Now(), "UpdateLatestTimeForFeedForUser")

	query := `
		UPDATE Feed
		SET latest = $1
		WHERE userid = $2 AND id = $3 AND deleted IS NULL
	`
	_, err := crdb.db.Exec(query, latest, u.UserId, id)
	return err
}

// UpdateEstimatedRefreshIntervalForFeedForUser sets the estimated refresh interval (in seconds) for the given feed.
func (crdb *Crdb) UpdateEstimatedRefreshIntervalForFeedForUser(u models.User, id models.FeedId, interval int) error {
	defer logElapsedTime(time.Now(), "UpdateEstimatedRefreshIntervalForFeedForUser")

	query := `
		UPDATE Feed
		SET estimated_refresh_interval = $1
		WHERE userid = $2 AND id = $3 AND deleted IS NULL
	`
	_, err := crdb.db.Exec(query, interval, u.UserId, id)
	return err
}

// UpdateFolderForFeedForUser updates the folder of the given feed.
// The new `folderId` must already exist and is enforced by a foreign key
// constraint on the `Feed` folder. The feed's articles are not touched: their
// folder is the feed's.
func (crdb *Crdb) UpdateFolderForFeedForUser(u models.User, feedId models.FeedId, folderId models.FolderId) error {
	defer logElapsedTime(time.Now(), "UpdateFolderForFeedForUser")

	query := `UPDATE Feed SET folder = $1 WHERE userid = $2 and id = $3`
	_, err := crdb.db.Exec(query, folderId, u.UserId, feedId)
	return err
}

// ErrFolderNameTaken reports a rename onto a name another of the user's
// folders already has. Names are unique per user, and two folders answering to
// one name could not be told apart by anyone looking at the list.
var ErrFolderNameTaken = errors.New("folder name is already taken")

// RenameFolderForUser gives one of the user's folders a new name, reporting a
// folder that is not theirs as sql.ErrNoRows.
//
// The root is excluded by the statement itself rather than left to callers:
// its stored name is how it is found, so renaming it would leave the user with
// no root at all.
func (crdb *Crdb) RenameFolderForUser(u models.User, folderId models.FolderId, name string) error {
	defer logElapsedTime(time.Now(), "RenameFolderForUser")

	if err := models.ValidateFolderName(name); err != nil {
		return err
	}

	query := `UPDATE Folder SET name = $3 WHERE userid = $1 AND id = $2 AND name != $4`
	res, err := crdb.db.Exec(query, u.UserId, folderId, name, models.RootFolder)
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code.Name() == "unique_violation" {
			return ErrFolderNameTaken
		}
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UpdateArticleParsedContentForUser updates the parsed content column of the article.
func (crdb *Crdb) UpdateArticleParsedContentForUser(u models.User, articleID models.ArticleId, parsed string) error {
	defer logElapsedTime(time.Now(), "UpdateArticleParsedContentForUser")

	query := `UPDATE Article SET parsed = $1 WHERE userid = $2 AND id = $3`
	_, err := crdb.db.Exec(query, parsed, u.UserId, articleID)
	return err
}

/*******************************************************************************
 * Content retrieval
 ******************************************************************************/

// GetFolderChildrenForUser returns a list of IDs corresponding to folders
// under the given folder ID.
func (crdb *Crdb) GetFolderChildrenForUser(u models.User, id models.FolderId) ([]models.FolderId, error) {
	defer logElapsedTime(time.Now(), "GetFolderChildrenForUser")

	var children []models.FolderId

	query := `SELECT child FROM FolderChildren WHERE userid = $1 AND parent = $2`
	rows, err := crdb.db.Query(query, u.UserId, id)
	defer closeSilent(rows)

	if err != nil {
		return children, err
	}

	var childID models.FolderId
	for rows.Next() {
		if err = rows.Scan(&childID); err != nil {
			return children, err
		}
		children = append(children, childID)
	}
	return children, err
}

// GetAllFoldersForUser returns a list of all folders in the database for the
// given user.
func (crdb *Crdb) GetAllFoldersForUser(u models.User) ([]models.Folder, error) {
	defer logElapsedTime(time.Now(), "GetAllFoldersForUser")

	// TODO: Consider returning a map[models.FolderId]models.Folder instead.
	var folders []models.Folder

	query := `SELECT id, name FROM Folder WHERE userid = $1`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)

	if err != nil {
		return folders, err
	}

	for rows.Next() {
		f := models.Folder{}
		if err = rows.Scan(&f.ID, &f.Name); err != nil {
			return folders, err
		}
		folders = append(folders, f)
	}

	return folders, err
}

// GetAllFeedsForUser returns a list of all feeds in the database for the
// given user.
// GetFeedForUser returns a single feed belonging to the user.
//
// Ownership is part of the lookup rather than a check afterwards, so a feed
// belonging to somebody else is reported the same way as one that does not
// exist: sql.ErrNoRows. That distinction is not the caller's to make, and an
// endpoint that could make it would answer whether an ID is in use.
func (crdb *Crdb) GetFeedForUser(u models.User, feedId models.FeedId) (models.Feed, error) {
	defer logElapsedTime(time.Now(), "GetFeedForUser")

	var f models.Feed
	query := `
		SELECT id, folder, title, description, url, link, latest, estimated_refresh_interval, titleoverridden
		FROM Feed
		WHERE userid = $1 AND id = $2 AND deleted IS NULL
	`
	err := crdb.db.QueryRow(query, u.UserId, feedId).Scan(
		&f.ID, &f.FolderID, &f.Title, &f.Description, &f.URL, &f.Link, &f.Latest,
		&f.EstimatedRefreshInterval, &f.TitleOverridden)
	if err != nil {
		return models.Feed{}, err
	}
	return f, nil
}

// GetRootFolderForUser returns the folder that holds a user's feeds that are
// not in any folder of their own.
//
// The root is a real row rather than a null folder because every feed is
// required to have a folder. It is an implementation detail: its name is a
// sentinel, not something a user chose, and it should not reach a client as a
// folder they can see.
func (crdb *Crdb) GetRootFolderForUser(u models.User) (models.Folder, error) {
	defer logElapsedTime(time.Now(), "GetRootFolderForUser")

	var f models.Folder
	query := `SELECT id, name FROM Folder WHERE userid = $1 AND name = $2`
	if err := crdb.db.QueryRow(query, u.UserId, models.RootFolder).Scan(&f.ID, &f.Name); err != nil {
		return models.Folder{}, err
	}
	return f, nil
}

// GetFeedByUrlForUser returns the user's feed with the given URL, or
// sql.ErrNoRows if they are not subscribed to it.
//
// The user's own feeds are the search space, so this answers "am I already
// subscribed to this" without telling the asker anything about anyone else.
// Nothing stops one user holding the same URL twice -- the uniqueness
// constraint is on a hash that includes the title -- so the lowest ID is
// returned to keep repeated asks consistent.
func (crdb *Crdb) GetFeedByUrlForUser(u models.User, url string) (models.Feed, error) {
	defer logElapsedTime(time.Now(), "GetFeedByUrlForUser")

	var f models.Feed
	query := `
		SELECT id, folder, title, description, url, link, latest, estimated_refresh_interval, titleoverridden
		FROM Feed
		WHERE userid = $1 AND url = $2 AND deleted IS NULL
		ORDER BY id
		LIMIT 1
	`
	err := crdb.db.QueryRow(query, u.UserId, url).Scan(
		&f.ID, &f.FolderID, &f.Title, &f.Description, &f.URL, &f.Link, &f.Latest,
		&f.EstimatedRefreshInterval, &f.TitleOverridden)
	if err != nil {
		return models.Feed{}, err
	}
	return f, nil
}

// GetFolderForUser returns a single folder belonging to the user, reporting a
// folder that is not theirs as sql.ErrNoRows for the same reason as
// GetFeedForUser.
func (crdb *Crdb) GetFolderForUser(u models.User, folderId models.FolderId) (models.Folder, error) {
	defer logElapsedTime(time.Now(), "GetFolderForUser")

	var f models.Folder
	query := `SELECT id, name FROM Folder WHERE userid = $1 AND id = $2`
	if err := crdb.db.QueryRow(query, u.UserId, folderId).Scan(&f.ID, &f.Name); err != nil {
		return models.Folder{}, err
	}
	return f, nil
}

func (crdb *Crdb) GetAllFeedsForUser(u models.User) ([]models.Feed, error) {
	defer logElapsedTime(time.Now(), "GetAllFeedsForUser")

	var feeds []models.Feed

	query := `
		SELECT id, folder, title, description, url, link, latest, estimated_refresh_interval, titleoverridden
		FROM Feed
		WHERE userid = $1 AND deleted IS NULL
	`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)

	if err != nil {
		return feeds, err
	}

	for rows.Next() {
		f := models.Feed{}
		if err = rows.Scan(&f.ID, &f.FolderID, &f.Title, &f.Description, &f.URL, &f.Link, &f.Latest, &f.EstimatedRefreshInterval, &f.TitleOverridden); err != nil {
			return feeds, err
		}
		feeds = append(feeds, f)
	}

	return feeds, err
}

// GetFeedsInFolderForUser returns a list of feeds directly under the given
// folder for the given user.
func (crdb *Crdb) GetFeedsInFolderForUser(u models.User, folderId models.FolderId) ([]models.Feed, error) {
	defer logElapsedTime(time.Now(), "GetFeedsInFolderForUser")

	var feeds []models.Feed

	query := `SELECT id, title, url FROM Feed WHERE userid = $1 AND folder = $2 AND deleted IS NULL`
	rows, err := crdb.db.Query(query, u.UserId, folderId)
	defer closeSilent(rows)

	if err != nil {
		return feeds, err
	}

	for rows.Next() {
		feed := models.Feed{}
		if err := rows.Scan(&feed.ID, &feed.Title, &feed.URL); err != nil {
			return feeds, err
		}
		feeds = append(feeds, feed)
	}
	return feeds, nil
}

// GetFeedsPerFolderForUser returns a map of folder ID to an array of feed IDs.
func (crdb *Crdb) GetFeedsPerFolderForUser(u models.User) (map[models.FolderId][]models.FeedId, error) {
	defer logElapsedTime(time.Now(), "GetFeedsPerFolderForUser")

	resp := map[models.FolderId][]models.FeedId{}

	query := `SELECT folder, id FROM Feed WHERE userid = $1 AND deleted IS NULL`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)

	if err != nil {
		return resp, err
	}

	var folderID models.FolderId
	var feedID models.FeedId
	for rows.Next() {
		if err = rows.Scan(&folderID, &feedID); err != nil {
			return resp, err
		}
		resp[folderID] = append(resp[folderID], feedID)
	}

	return resp, err
}

// GetFolderFeedTreeForUser returns a root Folder object with associated feeds
// and recursively populated subfolders.
func (crdb *Crdb) GetFolderFeedTreeForUser(u models.User) (*models.Folder, error) {
	defer logElapsedTime(time.Now(), "GetFolderFeedTreeForUser")

	// TODO: Make this method into a transaction.

	// Determine the root ID
	root, err := crdb.GetRootFolderForUser(u)
	if err != nil {
		return nil, err
	}
	rootId := root.ID

	// Create a map from ID to Folder
	folders, err := crdb.GetAllFoldersForUser(u)
	if err != nil {
		return nil, fmt.Errorf("error getting all folder for user: %w", err)
	}

	folderMap := make(map[models.FolderId]*models.Folder)
	for id := range folders {
		folderMap[folders[id].ID] = &folders[id]
	}

	// Assemble the folder parent/child relationships
	query := `SELECT parent, child FROM FolderChildren WHERE userid = $1`
	folderChildren, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(folderChildren)

	if err != nil {
		return nil, fmt.Errorf("failed to get folder hierarchy: %w", err)
	}

	for folderChildren.Next() {
		var parentID, childID models.FolderId
		if err := folderChildren.Scan(&parentID, &childID); err != nil {
			return nil, fmt.Errorf("failed to scan folder child relationship: %w", err)
		}
		if parent, ok := folderMap[parentID]; ok {
			if child, ok := folderMap[childID]; ok {
				parent.Folders = append(parent.Folders, *child)
			}
		}
	}
	if err = folderChildren.Err(); err != nil {
		return nil, fmt.Errorf("error iterating over folder hierarchy: %w", err)
	}

	// Map all feeds to their respective folders
	feeds, err := crdb.GetAllFeedsForUser(u)
	if err != nil {
		return nil, fmt.Errorf("error getting all feeds for user: %w", err)
	}

	for _, f := range feeds {
		if folder, ok := folderMap[f.FolderID]; ok {
			folder.Feed = append(folder.Feed, f)
		}
	}

	rootFolder, ok := folderMap[rootId]
	if !ok {
		return nil, fmt.Errorf("root folder not found in folder map for user %s", u.UserId)
	}

	return rootFolder, nil
}

// GetAllFaviconsForUser returns a map of feed ID to a base64 representation of
// its favicon. Feeds with no favicons are not part of the returned map.
func (crdb *Crdb) GetAllFaviconsForUser(u models.User) (map[models.FeedId]string, error) {
	defer logElapsedTime(time.Now(), "GetAllFaviconsForUser")

	// TODO: Consider returning a Favicon model type.
	favicons := map[models.FeedId]string{}

	query := `
		SELECT id, mime, favicon
		FROM Feed
		WHERE userid = $1 AND favicon IS NOT NULL AND deleted IS NULL
	`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)

	if err != nil {
		return favicons, err
	}

	var id models.FeedId
	var mime string
	var favicon string
	for rows.Next() {
		if err = rows.Scan(&id, &mime, &favicon); err != nil {
			return favicons, err
		}
		favicons[id] = fmt.Sprintf("%s;base64,%s", mime, favicon)
	}
	return favicons, err
}

// GetFaviconHashesForUser returns the hash of each of the user's feeds'
// favicons, which names the URL the favicon is served at. Feeds with no favicon
// are not part of the returned map.
func (crdb *Crdb) GetFaviconHashesForUser(u models.User) (map[models.FeedId]string, error) {
	defer logElapsedTime(time.Now(), "GetFaviconHashesForUser")

	hashes := map[models.FeedId]string{}

	// The conditions are the predicate of the index holding just the hashes,
	// which spares reading the favicons stored beside them.
	query := `
		SELECT id, faviconhash
		FROM Feed
		WHERE userid = $1 AND faviconhash IS NOT NULL AND deleted IS NULL
	`
	rows, err := crdb.db.Query(query, u.UserId)
	defer closeSilent(rows)

	if err != nil {
		return hashes, err
	}

	for rows.Next() {
		var id models.FeedId
		var hash string
		if err = rows.Scan(&id, &hash); err != nil {
			return hashes, err
		}
		hashes[id] = hash
	}
	return hashes, rows.Err()
}

// GetFaviconByHash returns the MIME type and bytes of the favicon with the
// given hash, or sql.ErrNoRows if no feed has it.
//
// Any user's feed answers. The hash is of the image itself, so every feed
// carrying it carries the same image, and serving it says nothing about whose
// feed it came from.
func (crdb *Crdb) GetFaviconByHash(hash string) (string, []byte, error) {
	defer logElapsedTime(time.Now(), "GetFaviconByHash")

	var mime, encoded string
	query := `
		SELECT mime, favicon
		FROM Feed
		WHERE faviconhash = $1 AND faviconhash IS NOT NULL
		LIMIT 1
	`
	if err := crdb.db.QueryRow(query, hash).Scan(&mime, &encoded); err != nil {
		return "", nil, err
	}
	img, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", nil, fmt.Errorf("stored favicon is not base64: %w", err)
	}
	return mime, img, nil
}

// liveArticles restricts a read of Article to articles whose feed the user is
// still subscribed to. Every read a client can reach carries it: the articles
// of a feed unsubscribed from stay stored until the garbage collector removes
// them with the feed, so that re-adding it can bring them back. It names the
// user as $1, which every such query already binds.
const liveArticles = `feed NOT IN (SELECT id FROM Feed WHERE userid = $1 AND deleted IS NOT NULL)`

// articleMetaQuery is the one shape behind every filtered metadata read. The
// conditions it substitutes come from articleMetaConditions, built from
// constants and numbered placeholders, never from caller input; every value
// travels as a bound parameter.
var articleMetaQuery = template.Must(template.New("articleMeta").Parse(`
		SELECT id, feed, date
		FROM Article
		WHERE userid = $1 AND id > $2 AND ` + liveArticles + `
		{{- range .}}
		  AND {{.}}
		{{- end}}
		ORDER BY id LIMIT $3
	`))

// articleMetaConditions returns the conditions selecting a stream's articles
// within a cursor, beyond the user, ID bound and liveness that articleMetaQuery
// always applies, with the values they bind. Placeholders are numbered from $4,
// after the three the query binds itself.
//
// A folder stream is given the folder's feeds rather than a subquery finding
// them. With the feeds as values the planner reads just those feeds'
// articles, or the user's; with a subquery it estimates how many feeds it
// will find, and when it guesses none, reads every user's articles in ID
// order looking for the few it wants.
func articleMetaConditions(stream models.Stream, cursor models.StreamCursor, folderFeeds []models.FeedId) ([]string, []any, error) {
	fragments, err := articleMetaFragments(stream.Filter)
	if err != nil {
		return nil, nil, err
	}

	conditions := []string{fragments.Filter}
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", 3+len(args))
	}

	if stream.ExcludeRead {
		conditions = append(conditions, "NOT read")
	}
	if stream.FeedID != 0 {
		conditions = append(conditions, "feed = "+bind(stream.FeedID))
	}
	if stream.FolderID != 0 {
		conditions = append(conditions, "feed = ANY("+bind(pq.Array(int64s(folderFeeds)))+")")
	}
	if !cursor.Since.IsZero() {
		conditions = append(conditions, fragments.SinceColumn+" > "+bind(cursor.Since))
	}
	return conditions, args, nil
}

// articleMetaQueryFragments are the parts of a read that a stream filter
// decides.
type articleMetaQueryFragments struct {
	// Filter is the predicate selecting the stream's articles.
	Filter string
	// SinceColumn is the timestamp column a time bound applies to, or empty
	// for an unbounded query.
	SinceColumn string
}

// articleMetaFragments returns the query fragments for a stream filter.
//
// A time bound applies to whichever column records when an article entered the
// stream. For the read stream that is readat, which is NULL for an article read
// before the column existed; such an article is left out rather than dated by a
// guess, and the garbage collector retires the population within its keep
// window.
func articleMetaFragments(filter models.StreamFilter) (articleMetaQueryFragments, error) {
	switch filter {
	case models.StreamFilterRead:
		return articleMetaQueryFragments{Filter: "read", SinceColumn: "readat"}, nil
	case models.StreamFilterUnread:
		return articleMetaQueryFragments{Filter: "NOT read", SinceColumn: "date"}, nil
	case models.StreamFilterSaved:
		return articleMetaQueryFragments{Filter: "saved", SinceColumn: "date"}, nil
	case models.StreamFilterUnsaved:
		return articleMetaQueryFragments{Filter: "NOT saved", SinceColumn: "date"}, nil
	case models.StreamFilterAll:
		return articleMetaQueryFragments{Filter: "TRUE", SinceColumn: "date"}, nil
	default:
		return articleMetaQueryFragments{}, fmt.Errorf("invalid filter: %+v", filter)
	}
}

// GetArticleMetaWithFilterForUser returns a list of <=`limit` articles in
// `stream` within `cursor`. Only metadata fields are returned, not content.
func (crdb *Crdb) GetArticleMetaWithFilterForUser(u models.User, stream models.Stream, limit int, cursor models.StreamCursor) ([]models.ArticleMeta, error) {
	defer logElapsedTime(time.Now(), "GetUnreadArticleMetaForUser")

	var articles []models.ArticleMeta
	var rows *sql.Rows

	if limit == -1 {
		limit = MaxFetchedRows
	}
	sinceID := cursor.SinceID
	if sinceID == -1 {
		sinceID = 0
	}

	// An article's folder is its feed's, so a folder stream is the articles of
	// the feeds filed in it. A folder holding none has no articles to read.
	var folderFeeds []models.FeedId
	if stream.FolderID != 0 {
		query := `SELECT id FROM Feed WHERE userid = $1 AND folder = $2 AND deleted IS NULL`
		rows, err := crdb.db.Query(query, u.UserId, stream.FolderID)
		if err != nil {
			return articles, fmt.Errorf("failed to find the folder's feeds: %w", err)
		}
		for rows.Next() {
			var id models.FeedId
			if err = rows.Scan(&id); err != nil {
				closeSilent(rows)
				return articles, err
			}
			folderFeeds = append(folderFeeds, id)
		}
		closeSilent(rows)
		if err = rows.Err(); err != nil {
			return articles, err
		}
		if len(folderFeeds) == 0 {
			return articles, nil
		}
	}

	conditions, bound, err := articleMetaConditions(stream, cursor, folderFeeds)
	if err != nil {
		return articles, err
	}
	args := append([]any{u.UserId, sinceID, limit}, bound...)

	var query strings.Builder
	if err = articleMetaQuery.Execute(&query, conditions); err != nil {
		return articles, fmt.Errorf("failed to build article metadata query: %w", err)
	}

	rows, err = crdb.db.Query(query.String(), args...)
	defer closeSilent(rows)

	if err != nil {
		return articles, err
	}

	for rows.Next() {
		a := models.ArticleMeta{}
		if err = rows.Scan(
			&a.ID, &a.FeedID, &a.Date); err != nil {
			return articles, err
		}
		articles = append(articles, a)
	}
	return articles, err
}

// GetArticleContentsForUser returns the text of articles owned by the user,
// in ID order starting after the given ID, with only the fields that can carry
// rewritten URLs populated.
//
// Paged rather than returned whole because the content of every article at once
// is far more than needs to be held to rewrite one.
func (crdb *Crdb) GetArticleContentsForUser(u models.User, afterID models.ArticleId, limit int) ([]models.Article, error) {
	defer logElapsedTime(time.Now(), "GetArticleContentsForUser")

	var articles []models.Article

	query := `
		SELECT id, summary, content FROM Article
		WHERE userid = $1 AND id > $2
		ORDER BY id
		LIMIT $3`
	rows, err := crdb.db.Query(query, u.UserId, afterID, limit)
	defer closeSilent(rows)

	if err != nil {
		return articles, err
	}

	for rows.Next() {
		a := models.Article{}
		if err = rows.Scan(&a.ID, &a.Summary, &a.Content); err != nil {
			return articles, err
		}
		articles = append(articles, a)
	}

	return articles, rows.Err()
}

// UpdateArticleContentForUser replaces the text of a single article.
func (crdb *Crdb) UpdateArticleContentForUser(u models.User, id models.ArticleId, summary string, content string) error {
	defer logElapsedTime(time.Now(), "UpdateArticleContentForUser")

	query := `UPDATE Article SET summary = $1, content = $2 WHERE userid = $3 AND id = $4`
	_, err := crdb.db.Exec(query, summary, content, u.UserId, id)
	return err
}

// GetArticlesForUser returns articles from the specified list.
func (crdb *Crdb) GetArticlesForUser(u models.User, ids []models.ArticleId) ([]models.Article, error) {
	defer logElapsedTime(time.Now(), "GetArticlesForUser")

	var articles []models.Article
	var rows *sql.Rows
	var err error

	query := `
		SELECT id, feed, title, summary, content, parsed, link, date
		FROM Article
		WHERE userid = $1 AND id = ANY($2) AND ` + liveArticles
	rows, err = crdb.db.Query(query, u.UserId, pq.Array(int64s(ids)))
	defer closeSilent(rows)

	if err != nil {
		return articles, err
	}

	for rows.Next() {
		a := models.Article{}
		if err = rows.Scan(
			&a.ID, &a.FeedID, &a.Title, &a.Summary, &a.Content, &a.Parsed, &a.Link, &a.Date); err != nil {
			return articles, err
		}
		articles = append(articles, a)
	}
	return articles, err
}

// GetArticlesWithFilterForUser returns a list of <=`limit` articles with
// `filter` after `sinceId`.
func (crdb *Crdb) GetArticlesWithFilterForUser(u models.User, filter models.StreamFilter, limit int, sinceID models.ArticleId) ([]models.Article, error) {
	defer logElapsedTime(time.Now(), "GetUnreadArticlesForUser")

	var articles []models.Article
	var rows *sql.Rows
	var err error

	if limit == -1 {
		limit = MaxFetchedRows
	}
	if sinceID == -1 {
		sinceID = 0
	}

	fragments, err := articleMetaFragments(filter)
	if err != nil {
		return articles, err
	}
	query := `
		SELECT id, feed, title, summary, content, parsed, link, date
		FROM Article
		WHERE userid = $1 AND id > $2 AND ` + fragments.Filter + ` AND ` + liveArticles + `
		ORDER BY id LIMIT $3
	`

	rows, err = crdb.db.Query(query, u.UserId, sinceID, limit)
	defer closeSilent(rows)

	if err != nil {
		return articles, err
	}

	for rows.Next() {
		a := models.Article{}
		if err = rows.Scan(
			&a.ID, &a.FeedID, &a.Title, &a.Summary, &a.Content, &a.Parsed, &a.Link, &a.Date); err != nil {
			return articles, err
		}
		articles = append(articles, a)
	}
	return articles, err
}

// GetArticlesForFeedForUser returns a list of articles for the
// given feed ID and user.
func (crdb *Crdb) GetArticlesForFeedForUser(u models.User, feedId models.FeedId) ([]models.Article, error) {
	defer logElapsedTime(time.Now(), "GetUnreadArticlesForFeedForUser")

	var articles []models.Article
	var rows *sql.Rows
	var err error

	query := `
		SELECT id, feed, title, summary, content, parsed, link, read, saved, date
		FROM Article
		WHERE userid = $1 AND feed = $2
	`
	rows, err = crdb.db.Query(query, u.UserId, feedId)
	defer closeSilent(rows)

	if err != nil {
		return articles, err
	}

	for rows.Next() {
		a := models.Article{}
		if err = rows.Scan(
			&a.ID, &a.FeedID, &a.Title, &a.Summary, &a.Content, &a.Parsed, &a.Link, &a.Read, &a.Saved, &a.Date); err != nil {
			return articles, err
		}
		articles = append(articles, a)
	}
	return articles, err
}

/*******************************************************************************
 * OPML
 ******************************************************************************/

// ImportOpmlForUser inserts folders from the given OPML object into the
// database for the given user.
func (crdb *Crdb) ImportOpmlForUser(u models.User, opml *opml.Opml) error {
	root := opml.Folders
	rootID, err := crdb.InsertFolderForUser(u, root, 0)
	if err != nil {
		return err
	}
	root.ID = rootID

	return importChildrenForUser(crdb, u, root)
}

func importChildrenForUser(crdb *Crdb, u models.User, parent models.Folder) error {
	var err error
	for _, f := range parent.Feed {
		feedID, err := crdb.InsertFeedForUser(u, f, parent.ID)
		if err != nil {
			return err
		}
		f.ID = feedID
	}

	for _, child := range parent.Folders {
		childID, err := crdb.InsertFolderForUser(u, child, parent.ID)
		if err != nil {
			return err
		}
		child.ID = childID

		if err = importChildrenForUser(crdb, u, child); err != nil {
			return err
		}
	}
	return err
}

/*******************************************************************************
 * Helper methods
 ******************************************************************************/

func closeSilent(rows *sql.Rows) {
	if rows == nil {
		log.Warningf("WARNING: Rows object is nil, nothing to close.")
		return
	}

	err := rows.Close()
	if err != nil {
		log.Warningf("Failed to close rows: %+v", rows)
	}
}

func rollbackSilent(tx *sql.Tx) {
	if tx == nil {
		log.Warningf("WARNING: Transaction object is nil, nothing to rollback.")
		return
	}
	_ = tx.Rollback()
}
