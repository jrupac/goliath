package admin

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jrupac/goliath/fetch"
	log "github.com/jrupac/goliath/logging"
	"github.com/jrupac/goliath/models"
	"github.com/jrupac/goliath/storage"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

var (
	adminPort = flag.Int("adminPort", 9997, "Port of gRPC admin server.")
)

type server struct {
	UnimplementedAdminServiceServer
	db   storage.Database
	subs fetch.Subscriptions
}

// AddUser adds a user with the given name and password.
func (s *server) AddUser(_ context.Context, req *AddUserRequest) (*AddUserResponse, error) {
	if err := models.ValidateUsername(req.Username); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if req.Password == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Password")
	}

	user, err := models.NewUser(req.Username, models.Secret(req.Password))
	if err != nil {
		log.Warningf("while deriving credentials for new user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not derive credentials")
	}

	switch user, err = s.db.InsertUser(user); {
	case errors.Is(err, storage.ErrUserExists):
		return nil, status.Errorf(codes.AlreadyExists, "a user named %q already exists, ignoring case", req.Username)
	case errors.Is(err, storage.ErrUserPendingPurge):
		return nil, status.Errorf(codes.AlreadyExists,
			"a deleted user named %q, ignoring case, has not yet been purged; restore them or wait", req.Username)
	case err != nil:
		log.Warningf("while adding user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not add user")
	}

	log.Infof("Added user %s (%s).", user.Username, user.UserId)
	return &AddUserResponse{UserId: string(user.UserId)}, nil
}

// ListUsers returns every user with counts of what each holds.
func (s *server) ListUsers(_ context.Context, _ *ListUsersRequest) (*ListUsersResponse, error) {
	summaries, err := s.db.GetUserSummaries()
	if err != nil {
		log.Warningf("while listing users: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not list users")
	}

	resp := &ListUsersResponse{}
	for _, u := range summaries {
		s := &UserSummary{
			UserId:       string(u.User.UserId),
			Username:     u.User.Username,
			FeedCount:    u.Feeds,
			FolderCount:  u.Folders,
			ArticleCount: u.Articles,
			UnreadCount:  u.Unread,
			SessionCount: u.Sessions,
		}
		if !u.Deleted.IsZero() {
			s.DeletedUnixSec = u.Deleted.Unix()
		}
		resp.User = append(resp.User, s)
	}
	return resp, nil
}

// DeleteUser marks a user deleted, signing them out and stopping their feeds,
// and leaves what they own for the garbage collector.
func (s *server) DeleteUser(_ context.Context, req *DeleteUserRequest) (*DeleteUserResponse, error) {
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	// Read before the deletion, after which the user is no longer found. A
	// feed added in between is caught by the next reconcile, which leaves out
	// deleted users.
	feeds, err := s.db.GetAllFeedsForUser(user)
	if err != nil {
		log.Warningf("while listing feeds of user to delete: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not list feeds for user")
	}

	switch del, err := s.db.TombstoneUser(user); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, status.Errorf(codes.NotFound, "could not find user")
	case err != nil:
		log.Warningf("while deleting user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not delete user")
	default:
		for _, f := range feeds {
			s.subs.Unschedule(user, f.ID)
		}
		purgeAfter := time.Now().Add(storage.DeletedUserRetention())
		log.Infof("Deleted user %s (%s) holding %d feeds and %d articles, revoking %d sessions; purge after %s.",
			user.Username, user.UserId, del.Feeds, del.Articles, del.Sessions, purgeAfter)
		return &DeleteUserResponse{
			FeedCount:         del.Feeds,
			ArticleCount:      del.Articles,
			SessionCount:      del.Sessions,
			PurgeAfterUnixSec: purgeAfter.Unix(),
		}, nil
	}
}

// RestoreUser undoes the deletion of a user who has not yet been purged, and
// resumes fetching their feeds.
func (s *server) RestoreUser(_ context.Context, req *RestoreUserRequest) (*RestoreUserResponse, error) {
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.RestoreUser(req.Username, storage.DeletedUserCutoff())
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, status.Errorf(codes.NotFound,
			"no deleted user by that name who is still within the retention window")
	case err != nil:
		log.Warningf("while restoring user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not restore user")
	}

	// Scheduled now rather than left for the next reconcile, which would pick
	// them up within its interval anyway.
	feeds, err := s.db.GetAllFeedsForUser(user)
	if err != nil {
		log.Warningf("restored user %s but could not list their feeds to schedule: %+v", user.Username, err)
	}
	for _, f := range feeds {
		s.subs.Schedule(user, f.ID)
	}
	log.Infof("Restored user %s (%s) with %d feeds.", user.Username, user.UserId, len(feeds))
	return &RestoreUserResponse{}, nil
}

// authSchemeToProto maps a stored scheme onto the wire enum. A scheme with no
// counterpart is reported as unspecified rather than guessed at, which is what
// the unspecified value is for.
func authSchemeToProto(scheme models.AuthScheme) AuthScheme {
	switch scheme {
	case models.AuthSchemeGReader:
		return AuthScheme_AUTH_SCHEME_GREADER
	case models.AuthSchemeWeb:
		return AuthScheme_AUTH_SCHEME_WEB
	default:
		return AuthScheme_AUTH_SCHEME_UNSPECIFIED
	}
}

// ListSessions returns the unexpired sessions belonging to the user.
func (s *server) ListSessions(_ context.Context, req *ListSessionsRequest) (*ListSessionsResponse, error) {
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	sessions, err := s.db.GetSessionsForUser(user)
	if err != nil {
		log.Warningf("while listing sessions for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not list sessions for user")
	}

	resp := &ListSessionsResponse{}
	for _, sess := range sessions {
		resp.Session = append(resp.Session, &Session{
			SessionId:       string(sess.SessionId),
			Scheme:          authSchemeToProto(sess.Scheme),
			CreatedUnixSec:  sess.Created.Unix(),
			LastSeenUnixSec: sess.LastSeen.Unix(),
			UserAgent:       sess.UserAgent,
		})
	}
	return resp, nil
}

// RevokeSessions revokes one session, or every session, belonging to the user.
func (s *server) RevokeSessions(_ context.Context, req *RevokeSessionsRequest) (*RevokeSessionsResponse, error) {
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}
	if req.GetTarget() == nil {
		return nil, status.Errorf(codes.InvalidArgument, "must specify SessionId or All")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	var revoked int64
	switch target := req.GetTarget().(type) {
	case *RevokeSessionsRequest_All:
		revoked, err = s.db.DeleteSessionsForUser(user)
	case *RevokeSessionsRequest_SessionId:
		if target.SessionId == "" {
			return nil, status.Errorf(codes.InvalidArgument, "must specify a non-empty SessionId")
		}
		revoked, err = s.db.DeleteSessionForUser(user, models.SessionId(target.SessionId))
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unrecognized revocation target")
	}
	if err != nil {
		log.Warningf("while revoking sessions for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not revoke sessions for user")
	}

	return &RevokeSessionsResponse{RevokedCount: revoked}, nil
}

// ChangePassword sets a new password for the user and revokes every session.
//
// Revocation is not optional. The point of changing a password is to end access
// from wherever the old one reached, and a session established under it would
// otherwise outlive it.
func (s *server) ChangePassword(_ context.Context, req *ChangePasswordRequest) (*ChangePasswordResponse, error) {
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}
	if req.Password == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Password")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	// Taken out of the request into a type that will not print itself, since
	// past this point it is only ever a credential.
	password := models.Secret(req.Password)

	hashed, err := bcrypt.GenerateFromPassword([]byte(password.Reveal()), bcrypt.DefaultCost)
	if err != nil {
		log.Warningf("while hashing new password: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not hash password")
	}

	if err = s.db.UpdateUserCredentials(
		user, models.Secret(hashed), models.DeriveUserKey(user.Username, password)); err != nil {
		log.Warningf("while updating credentials for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not update credentials for user")
	}

	// After the credentials, so that a failure above leaves the user's sessions
	// alone rather than logging them out for a change that did not happen.
	revoked, err := s.db.DeleteSessionsForUser(user)
	if err != nil {
		// The password did change, so this cannot be reported as a failure;
		// saying so would invite a retry that changes it again.
		log.Warningf("password changed but sessions were not revoked: %+v", err)
		return nil, status.Errorf(codes.DataLoss,
			"password was changed but existing sessions could not be revoked; revoke them explicitly")
	}

	log.Infof("Changed password for user %s and revoked %d sessions.", user.Username, revoked)
	return &ChangePasswordResponse{RevokedSessionCount: revoked}, nil
}

// resignBatchSize bounds how much article text is held at once while
// re-signing.
const resignBatchSize = 200

// ResignProxiedImages re-signs image proxy URLs in the user's stored articles.
func (s *server) ResignProxiedImages(_ context.Context, req *ResignProxiedImagesRequest) (*ResignProxiedImagesResponse, error) {
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	resp := &ResignProxiedImagesResponse{}

	// Walked in ID order rather than selected by pattern, so that the decision
	// about what needs signing is made by the same code that does the signing.
	var afterID models.ArticleId
	for {
		articles, err := s.db.GetArticleContentsForUser(user, afterID, resignBatchSize)
		if err != nil {
			log.Warningf("while reading articles to re-sign: %+v", err)
			return nil, status.Errorf(codes.Internal, "could not read articles for user")
		}
		if len(articles) == 0 {
			break
		}

		for _, a := range articles {
			afterID = a.ID
			resp.ArticlesScanned++

			summary, summarySigned := fetch.ResignProxiedImageUrls(a.Summary)
			content, contentSigned := fetch.ResignProxiedImageUrls(a.Content)
			if summarySigned+contentSigned == 0 {
				continue
			}

			resp.ArticlesUpdated++
			resp.UrlsSigned += int64(summarySigned + contentSigned)

			if req.DryRun {
				continue
			}
			if err = s.db.UpdateArticleContentForUser(user, a.ID, summary, content); err != nil {
				log.Warningf("while re-signing article %d: %+v", a.ID, err)
				return nil, status.Errorf(codes.Internal, "could not update article %d", a.ID)
			}
		}
	}

	log.Infof("Re-signed %d image URLs across %d of %d articles for %s (dry run: %t).",
		resp.UrlsSigned, resp.ArticlesUpdated, resp.ArticlesScanned, user.Username, req.DryRun)
	return resp, nil
}

// GetMuteWords retrieves the current muted words for the user.
func (s *server) GetMuteWords(_ context.Context, req *GetMuteWordsRequest) (*GetMuteWordsResponse, error) {
	resp := &GetMuteWordsResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	mutedWords, err := s.db.GetMuteWordsForUser(user)
	if err != nil {
		log.Warningf("while retrieving muted words for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not retrieve muted words for user")
	}

	for _, m := range mutedWords {
		resp.MuteWord = append(resp.MuteWord, m)
	}

	return resp, nil
}

// AddMuteWord adds specified mute words for a user.
func (s *server) AddMuteWord(_ context.Context, req *AddMuteWordRequest) (*AddMuteWordResponse, error) {
	resp := &AddMuteWordResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	if len(req.GetMuteWord()) == 0 {
		return resp, nil
	}

	// Make a unique, sorted list from the input
	uniqueMap := make(map[string]bool)
	for _, str := range req.GetMuteWord() {
		uniqueMap[strings.ToLower(str)] = true
	}
	muteWords := make([]string, 0, len(uniqueMap))
	for str := range uniqueMap {
		muteWords = append(muteWords, strings.ToLower(str))
	}
	sort.Strings(muteWords)

	err = s.db.UpdateMuteWordsForUser(user, muteWords)
	if err != nil {
		log.Warningf("while adding muted words for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not insert mute words")
	}

	return resp, nil
}

// DeleteMuteWord removes the specified mute words for a user.
func (s *server) DeleteMuteWord(_ context.Context, req *DeleteMuteWordRequest) (*DeleteMuteWordResponse, error) {
	resp := &DeleteMuteWordResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	if len(req.GetMuteWord()) == 0 {
		return resp, nil
	}

	// Make a unique, sorted list from the input
	uniqueMap := make(map[string]bool)
	for _, str := range req.GetMuteWord() {
		uniqueMap[strings.ToLower(str)] = true
	}
	muteWords := make([]string, 0, len(uniqueMap))
	for str := range uniqueMap {
		muteWords = append(muteWords, strings.ToLower(str))
	}
	sort.Strings(muteWords)

	err = s.db.DeleteMuteWordsForUser(user, muteWords)
	if err != nil {
		log.Warningf("while deleting muted words for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not delete mute words")
	}

	return resp, nil
}

// GetUnmutedFeeds retrieves the current unmuted feeds for the user.
func (s *server) GetUnmutedFeeds(_ context.Context, req *GetUnmutedFeedsRequest) (*GetUnmutedFeedsResponse, error) {
	resp := &GetUnmutedFeedsResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	unmutedFeeds, err := s.db.GetUnmuteFeedsForUser(user)
	if err != nil {
		log.Warningf("while retrieving unmuted feeds for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not retrieve unmuted feeds for user")
	}

	for _, m := range unmutedFeeds {
		resp.UnmutedFeedId = append(resp.UnmutedFeedId, int64(m))
	}

	return resp, nil
}

// AddUnmutedFeed adds specified unmuted feeds for a user.
func (s *server) AddUnmutedFeed(_ context.Context, req *AddUnmutedFeedRequest) (*AddUnmutedFeedResponse, error) {
	resp := &AddUnmutedFeedResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	if len(req.GetUnmutedFeedId()) == 0 {
		return resp, nil
	}

	// Make a unique list from the input
	uniqueMap := make(map[models.FeedId]bool)
	for _, id := range req.GetUnmutedFeedId() {
		uniqueMap[models.FeedId(id)] = true
	}
	unmutedFeeds := make([]models.FeedId, 0, len(uniqueMap))
	for id := range uniqueMap {
		unmutedFeeds = append(unmutedFeeds, id)
	}

	err = s.db.UpdateUnmuteFeedsForUser(user, unmutedFeeds)
	if err != nil {
		log.Warningf("while adding unmute feeds for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not insert unmuted feeds")
	}

	return resp, nil
}

// DeleteUnmutedFeed removes the specified unmuted feeds for a user.
func (s *server) DeleteUnmutedFeed(_ context.Context, req *DeleteUnmutedFeedRequest) (*DeleteUnmutedFeedResponse, error) {
	resp := &DeleteUnmutedFeedResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	if len(req.GetUnmutedFeedId()) == 0 {
		return resp, nil
	}

	// Make a unique list from the input
	uniqueMap := make(map[models.FeedId]bool)
	for _, id := range req.GetUnmutedFeedId() {
		uniqueMap[models.FeedId(id)] = true
	}
	unmutedFeeds := make([]models.FeedId, 0, len(uniqueMap))
	for id := range uniqueMap {
		unmutedFeeds = append(unmutedFeeds, id)
	}

	err = s.db.DeleteUnmuteFeedsForUser(user, unmutedFeeds)
	if err != nil {
		log.Warningf("while deleting unmuted feeds for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not delete unmuted feeds")
	}

	return resp, nil
}

// AddFeed adds the specified feed into the database.
func (s *server) AddFeed(_ context.Context, req *AddFeedRequest) (*AddFeedResponse, error) {
	resp := &AddFeedResponse{}
	folderID := models.FolderId(-1)

	if req.Title == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Title")
	}
	if req.URL == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify URL")
	}
	if req.Link == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Link")
	}
	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	feed := models.Feed{
		Title:       req.Title,
		Description: req.Description,
		URL:         req.URL,
		Link:        req.Link,
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	if req.Folder != "" {
		folders, err := s.db.GetAllFoldersForUser(user)
		if err != nil {
			return nil, status.Error(codes.Internal, "internal error")
		}

		for _, f := range folders {
			if f.Name == req.Folder {
				folderID = f.ID
				break
			}
		}
	}

	if err = models.ValidateFolderName(req.Folder); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// Folder ID not found, so create a new one
	if folderID == -1 {
		newFolder := models.Folder{Name: req.Folder}
		folderID, err = s.db.InsertFolderForUser(user, newFolder, 0)
		if err != nil {
			log.Warningf("while creating folder %q for user %s: %+v", req.Folder, user.Username, err)
			return nil, status.Error(codes.DataLoss, "could not create new folder")
		}
	}

	feedID, err := s.db.InsertFeedForUser(user, feed, folderID)
	if err != nil {
		return resp, status.Error(codes.DataLoss, "failed to persist feed")
	}
	s.subs.Schedule(user, feedID)

	resp.Id = int64(feedID)

	// TODO: Indicate if feed already existed.
	return resp, nil
}

// GetFeeds lists all the feeds belonging to the requested user.
func (s *server) GetFeeds(_ context.Context, req *GetFeedsRequest) (*GetFeedsResponse, error) {
	resp := &GetFeedsResponse{}

	if req.Username == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Error(codes.NotFound, "could not find user")
	}

	feeds, err := s.db.GetAllFeedsForUser(user)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}

	for _, f := range feeds {
		resp.Feeds = append(resp.Feeds, &GetFeedsResponse_Feed{Id: int64(f.ID), Title: f.Title})
	}

	return resp, nil
}

// RemoveFeed unsubscribes the requested user from the requested feed. As when a
// client unsubscribes, the feed and its articles are removed by the garbage
// collector's next run.
func (s *server) RemoveFeed(_ context.Context, req *RemoveFeedRequest) (*RemoveFeedResponse, error) {
	resp := &RemoveFeedResponse{}

	if req.Username == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify Username")
	}
	if req.Id == 0 {
		return nil, status.Error(codes.InvalidArgument, "must specify non-zero Id")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Error(codes.NotFound, "could not find user")
	}

	switch err = s.db.TombstoneFeedForUser(user, models.FeedId(req.Id)); {
	case err == nil:
	case errors.Is(err, sql.ErrNoRows):
		return nil, status.Error(codes.InvalidArgument, "could not find feed")
	default:
		return nil, status.Error(codes.Internal, "internal error")
	}
	s.subs.Unschedule(user, models.FeedId(req.Id))

	return resp, nil
}

// EditFeed updates the requested feed for the requested user.
func (s *server) EditFeed(_ context.Context, req *EditFeedRequest) (*EditFeedResponse, error) {
	resp := &EditFeedResponse{}

	if req.Username == "" {
		return nil, status.Error(codes.InvalidArgument, "must specify Username")
	}
	if req.Id == 0 {
		return nil, status.Error(codes.InvalidArgument, "must specify non-zero Feed ID")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Error(codes.NotFound, "could not find user")
	}

	folders, err := s.db.GetAllFoldersForUser(user)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}

	var folderId models.FolderId = -1
	for _, f := range folders {
		if f.Name == req.Folder {
			folderId = f.ID
			break
		}
	}
	if folderId == -1 {
		return nil, status.Error(codes.InvalidArgument, "could not find folder")
	}

	err = s.db.UpdateFolderForFeedForUser(user, models.FeedId(req.Id), folderId)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}

	return resp, nil
}

// GetFeedMuteRegexes retrieves the current feed-specific mute regexes for a user.
func (s *server) GetFeedMuteRegexes(_ context.Context, req *GetFeedMuteRegexesRequest) (*GetFeedMuteRegexesResponse, error) {
	resp := &GetFeedMuteRegexesResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	rulesMap, err := s.db.GetFeedMuteRegexesForUser(user)
	if err != nil {
		log.Warningf("while retrieving feed mute regexes for user: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not retrieve feed mute regexes")
	}

	for feedId, regexes := range rulesMap {
		for _, r := range regexes {
			resp.Rules = append(resp.Rules, &FeedMuteRegexRule{
				FeedId: int64(feedId),
				Regex:  r,
			})
		}
	}

	return resp, nil
}

// AddFeedMuteRegex adds a feed-specific mute regex for a user.
func (s *server) AddFeedMuteRegex(_ context.Context, req *AddFeedMuteRegexRequest) (*AddFeedMuteRegexResponse, error) {
	resp := &AddFeedMuteRegexResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}
	if req.FeedId == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "must specify non-zero FeedId")
	}
	if req.Regex == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Regex")
	}

	// Validate regex syntax first
	if _, err := regexp.Compile(req.Regex); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid regex: %v", err)
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	// Check if feed exists for user
	feeds, err := s.db.GetAllFeedsForUser(user)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "could not fetch feeds")
	}
	feedExists := false
	for _, f := range feeds {
		if f.ID == models.FeedId(req.FeedId) {
			feedExists = true
			break
		}
	}
	if !feedExists {
		return nil, status.Errorf(codes.NotFound, "could not find feed with ID %d for user", req.FeedId)
	}

	err = s.db.AddMuteRegexForFeedForUser(user, models.FeedId(req.FeedId), req.Regex)
	if err != nil {
		log.Warningf("while adding feed mute regex: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not insert feed mute regex")
	}

	return resp, nil
}

// DeleteFeedMuteRegex deletes a feed-specific mute regex for a user.
func (s *server) DeleteFeedMuteRegex(_ context.Context, req *DeleteFeedMuteRegexRequest) (*DeleteFeedMuteRegexResponse, error) {
	resp := &DeleteFeedMuteRegexResponse{}

	if req.Username == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Username")
	}
	if req.FeedId == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "must specify non-zero FeedId")
	}
	if req.Regex == "" {
		return nil, status.Errorf(codes.InvalidArgument, "must specify Regex")
	}

	user, err := s.db.GetUserByUsername(req.Username)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "could not find user")
	}

	err = s.db.DeleteMuteRegexForFeedForUser(user, models.FeedId(req.FeedId), req.Regex)
	if err != nil {
		log.Warningf("while deleting feed mute regex: %+v", err)
		return nil, status.Errorf(codes.Internal, "could not delete feed mute regex")
	}

	return resp, nil
}

func newServer(d storage.Database, subs fetch.Subscriptions) AdminServiceServer {
	s := &server{db: d, subs: subs}
	return s
}

// Start starts the gRPC admin server on the configured port, which tells subs
// about every feed it adds or removes.
func Start(ctx context.Context, d storage.Database, subs fetch.Subscriptions) {
	lis, err := net.Listen("tcp", fmt.Sprintf(":%d", *adminPort))
	if err != nil {
		log.Warningf("failed to listen on admin port: %s", err)
		return
	}
	Serve(ctx, lis, d, subs)
}

// Serve runs the gRPC admin server on lis until ctx is cancelled.
func Serve(ctx context.Context, lis net.Listener, d storage.Database, subs fetch.Subscriptions) {
	log.Infof("Starting gRPC admin server on %s.", lis.Addr())

	s := grpc.NewServer(grpc.UnaryInterceptor(auditLog))

	RegisterAdminServiceServer(s, newServer(d, subs))
	reflection.Register(s)

	go func(s *grpc.Server) {
		select {
		case <-ctx.Done():
			log.Infof("Shutting down admin server.")
			s.GracefulStop()
		}
	}(s)

	if err := s.Serve(lis); err != nil {
		log.Infof("%s", err)
	}
}
