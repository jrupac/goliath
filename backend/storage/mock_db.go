package storage

import (
	"database/sql"
	"errors"
	"time"

	"github.com/jrupac/goliath/models"
	"github.com/jrupac/goliath/opml"
	"github.com/jrupac/goliath/schema"
)

// MockDB is a mock implementation of the Database interface for testing.
// It provides default no-op implementations for all methods.
// Tests can set public fields to control return values and track calls.
type MockDB struct {
	// Errors to return
	UpdateFeedMetadataForUserErr error
	InsertFaviconForUserErr      error

	// Call trackers
	InsertFaviconForUserCalled      bool
	UpdateFeedMetadataForUserCalled bool
	InsertedArticles                []models.Article
	MarkedArticleIds                []models.ArticleId

	// Sync channels
	GetAllUsersCalled  chan bool
	ProcessItemsCalled chan bool

	// Function overrides
	OnGetArticlesForFeedForUser                    func(u models.User, feedID models.FeedId) ([]models.Article, error)
	OnGetArticlesForUser                           func(u models.User, ids []models.ArticleId) ([]models.Article, error)
	OnMarkArticlesForUser                          func(u models.User, ids []models.ArticleId, mark models.MarkAction) (int64, error)
	OnUpdateArticleParsedContentForUser            func(u models.User, articleID models.ArticleId, parsed string) error
	OnGetAllUsers                                  func() ([]models.User, error)
	OnGetFaviconHashesForUser                      func(u models.User) (map[models.FeedId]string, error)
	OnGetFaviconByHash                             func(hash string) (string, []byte, error)
	OnGetAllFeedsForUser                           func(u models.User) ([]models.Feed, error)
	OnGetFeedsPerFolderForUser                     func(u models.User) (map[models.FolderId][]models.FeedId, error)
	OnGetAllRetrievalCaches                        func() (map[UserFeedKey]string, error)
	OnGetActiveFeedKeys                            func() (map[UserFeedKey]bool, error)
	OnPersistAllRetrievalCaches                    func(entries map[UserFeedKey][]byte) error
	OnGetLiveFeedKeys                              func() (map[UserFeedKey]bool, error)
	OnInsertArticlesForUser                        func(u models.User, feedID models.FeedId, articles []models.Article) (int, error)
	OnUpdateLatestTimeForFeedForUser               func(u models.User, feedID models.FeedId, latest time.Time) error
	OnUpdateEstimatedRefreshIntervalForFeedForUser func(u models.User, id models.FeedId, interval int) error
	OnGetUserByUsername                            func(username string) (models.User, error)
	OnUpdateUserCredentials                        func(u models.User, hashPass, key models.Secret) error
	OnGetArticleContentsForUser                    func(u models.User, afterID models.ArticleId, limit int) ([]models.Article, error)
	OnUpdateArticleContentForUser                  func(u models.User, id models.ArticleId, summary, content string) error
	OnCreateSession                                func(u models.User, scheme models.AuthScheme, userAgent string) (models.Secret, error)
	OnLookupSession                                func(token models.Secret) (models.User, models.Session, error)
	OnDeleteSessionForUser                         func(u models.User, id models.SessionId) (int64, error)
	OnGetArticleMetaWithFilterForUser              func(u models.User, stream models.Stream, limit int, cursor models.StreamCursor) ([]models.ArticleMeta, error)
	OnGetAllFoldersForUser                         func(u models.User) ([]models.Folder, error)
	OnGetFeedForUser                               func(u models.User, feedID models.FeedId) (models.Feed, error)
	OnGetFeedByUrlForUser                          func(u models.User, url string) (models.Feed, error)
	OnGetFolderForUser                             func(u models.User, folderID models.FolderId) (models.Folder, error)
	OnGetRootFolderForUser                         func(u models.User) (models.Folder, error)
	OnInsertFeedForUser                            func(u models.User, f models.Feed, folderID models.FolderId) (models.FeedId, error)
	OnUpdateFolderForFeedForUser                   func(u models.User, feedID models.FeedId, folderID models.FolderId) error
	OnUpdateFeedMetadataForUser                    func(u models.User, f models.Feed) error
	OnRenameFeedForUser                            func(u models.User, f models.Feed) error
	OnTombstoneFeedForUser                         func(u models.User, feedID models.FeedId) error
	OnRestoreFeedByUrlForUser                      func(u models.User, url string) (models.Feed, error)
	OnInsertFolderForUser                          func(u models.User, f models.Folder, parentID models.FolderId) (models.FolderId, error)
	OnRenameFolderForUser                          func(u models.User, folderID models.FolderId, name string) error
	OnDeleteFolderForUser                          func(u models.User, folderID models.FolderId) (int64, error)
	OnInsertUser                                   func(u models.User) (models.User, error)
	OnTombstoneUser                                func(u models.User) (models.UserDeletion, error)
	OnRestoreUser                                  func(username string, cutoff time.Time) (models.User, error)
	OnPurgeDeletedUsers                            func(before time.Time) (int64, int64, error)
	OnGetUserSummaries                             func() ([]models.UserSummary, error)
	OnGetReadingActivityForUser                    func(u models.User) ([]models.ReadingActivityBucket, error)
	OnGetFeedReadActivityForUser                   func(u models.User) ([]models.FeedReadActivityRow, error)
}

func (m *MockDB) Open(string) error { return nil }
func (m *MockDB) Close() error      { return nil }

func (m *MockDB) InsertUser(u models.User) (models.User, error) {
	if m.OnInsertUser != nil {
		return m.OnInsertUser(u)
	}
	return u, nil
}

func (m *MockDB) TombstoneUser(u models.User) (models.UserDeletion, error) {
	if m.OnTombstoneUser != nil {
		return m.OnTombstoneUser(u)
	}
	return models.UserDeletion{}, nil
}

func (m *MockDB) RestoreUser(username string, cutoff time.Time) (models.User, error) {
	if m.OnRestoreUser != nil {
		return m.OnRestoreUser(username, cutoff)
	}
	return models.User{}, sql.ErrNoRows
}

func (m *MockDB) PurgeDeletedUsers(before time.Time) (int64, int64, error) {
	if m.OnPurgeDeletedUsers != nil {
		return m.OnPurgeDeletedUsers(before)
	}
	return 0, 0, nil
}

func (m *MockDB) GetSchemaVersions() ([]schema.Applied, error) { return nil, nil }

func (m *MockDB) GetUserSummaries() ([]models.UserSummary, error) {
	if m.OnGetUserSummaries != nil {
		return m.OnGetUserSummaries()
	}
	return nil, nil
}

func (m *MockDB) GetAllUsers() ([]models.User, error) {
	if m.GetAllUsersCalled != nil {
		m.GetAllUsersCalled <- true
	}

	if m.OnGetAllUsers != nil {
		return m.OnGetAllUsers()
	}
	return nil, nil
}

func (m *MockDB) GetUserByKey(models.Secret) (models.User, error) { return models.User{}, nil }
func (m *MockDB) GetUserByUsername(username string) (models.User, error) {
	if m.OnGetUserByUsername != nil {
		return m.OnGetUserByUsername(username)
	}
	return models.User{}, nil
}

func (m *MockDB) UpdateUserCredentials(u models.User, hashPass models.Secret, key models.Secret) error {
	if m.OnUpdateUserCredentials != nil {
		return m.OnUpdateUserCredentials(u, hashPass, key)
	}
	return nil
}

func (m *MockDB) CreateSession(u models.User, scheme models.AuthScheme, userAgent string) (models.Secret, error) {
	if m.OnCreateSession != nil {
		return m.OnCreateSession(u, scheme, userAgent)
	}
	return "", nil
}

func (m *MockDB) LookupSession(token models.Secret) (models.User, models.Session, error) {
	if m.OnLookupSession != nil {
		return m.OnLookupSession(token)
	}
	return models.User{}, models.Session{}, errors.New("no such session")
}

func (m *MockDB) GetArticleContentsForUser(u models.User, afterID models.ArticleId, limit int) ([]models.Article, error) {
	if m.OnGetArticleContentsForUser != nil {
		return m.OnGetArticleContentsForUser(u, afterID, limit)
	}
	return nil, nil
}

func (m *MockDB) UpdateArticleContentForUser(u models.User, id models.ArticleId, summary, content string) error {
	if m.OnUpdateArticleContentForUser != nil {
		return m.OnUpdateArticleContentForUser(u, id, summary, content)
	}
	return nil
}

func (m *MockDB) GetSessionsForUser(models.User) ([]models.Session, error) { return nil, nil }

func (m *MockDB) DeleteSessionForUser(u models.User, id models.SessionId) (int64, error) {
	if m.OnDeleteSessionForUser != nil {
		return m.OnDeleteSessionForUser(u, id)
	}
	return 0, nil
}

func (m *MockDB) DeleteSessionsForUser(models.User) (int64, error)            { return 0, nil }
func (m *MockDB) DeleteExpiredSessions(time.Time) (int64, error)              { return 0, nil }
func (m *MockDB) GetMuteWordsForUser(models.User) ([]string, error)           { return nil, nil }
func (m *MockDB) UpdateMuteWordsForUser(models.User, []string) error          { return nil }
func (m *MockDB) DeleteMuteWordsForUser(models.User, []string) error          { return nil }
func (m *MockDB) GetUnmuteFeedsForUser(models.User) ([]models.FeedId, error)  { return nil, nil }
func (m *MockDB) UpdateUnmuteFeedsForUser(models.User, []models.FeedId) error { return nil }
func (m *MockDB) DeleteUnmuteFeedsForUser(models.User, []models.FeedId) error { return nil }

func (m *MockDB) GetFeedMuteRegexesForUser(models.User) (map[models.FeedId][]string, error) {
	return nil, nil
}
func (m *MockDB) GetMuteRegexesForFeedForUser(models.User, models.FeedId) ([]string, error) {
	return nil, nil
}
func (m *MockDB) AddMuteRegexForFeedForUser(models.User, models.FeedId, string) error    { return nil }
func (m *MockDB) DeleteMuteRegexForFeedForUser(models.User, models.FeedId, string) error { return nil }

func (m *MockDB) GetActiveFeedKeys() (map[UserFeedKey]bool, error) {
	if m.OnGetActiveFeedKeys != nil {
		return m.OnGetActiveFeedKeys()
	}
	return nil, nil
}
func (m *MockDB) GetLiveFeedKeys() (map[UserFeedKey]bool, error) {
	if m.OnGetLiveFeedKeys != nil {
		return m.OnGetLiveFeedKeys()
	}
	return nil, nil
}
func (m *MockDB) GetAllRetrievalCaches() (map[UserFeedKey]string, error) {
	if m.OnGetAllRetrievalCaches != nil {
		return m.OnGetAllRetrievalCaches()
	}
	return nil, nil
}
func (m *MockDB) PersistAllRetrievalCaches(entries map[UserFeedKey][]byte) error {
	if m.OnPersistAllRetrievalCaches != nil {
		return m.OnPersistAllRetrievalCaches(entries)
	}
	return nil
}
func (m *MockDB) InsertFeedForUser(u models.User, f models.Feed, folderID models.FolderId) (models.FeedId, error) {
	if m.OnInsertFeedForUser != nil {
		return m.OnInsertFeedForUser(u, f, folderID)
	}
	return 0, nil
}
func (m *MockDB) InsertFolderForUser(u models.User, f models.Folder, parentID models.FolderId) (models.FolderId, error) {
	if m.OnInsertFolderForUser != nil {
		return m.OnInsertFolderForUser(u, f, parentID)
	}
	return 0, nil
}
func (m *MockDB) RenameFolderForUser(u models.User, folderID models.FolderId, name string) error {
	if m.OnRenameFolderForUser != nil {
		return m.OnRenameFolderForUser(u, folderID, name)
	}
	return nil
}
func (m *MockDB) DeleteFolderForUser(u models.User, folderID models.FolderId) (int64, error) {
	if m.OnDeleteFolderForUser != nil {
		return m.OnDeleteFolderForUser(u, folderID)
	}
	return 0, nil
}
func (m *MockDB) DeleteArticlesForUser(models.User, time.Time) (int64, error)     { return 0, nil }
func (m *MockDB) DeleteArticlesByIdForUser(models.User, []models.ArticleId) error { return nil }
func (m *MockDB) TombstoneFeedForUser(u models.User, feedID models.FeedId) error {
	if m.OnTombstoneFeedForUser != nil {
		return m.OnTombstoneFeedForUser(u, feedID)
	}
	return nil
}
func (m *MockDB) RestoreFeedByUrlForUser(u models.User, url string) (models.Feed, error) {
	if m.OnRestoreFeedByUrlForUser != nil {
		return m.OnRestoreFeedByUrlForUser(u, url)
	}
	return models.Feed{}, sql.ErrNoRows
}
func (m *MockDB) PurgeDeletedFeeds(time.Time) (int64, int64, error) { return 0, 0, nil }
func (m *MockDB) MarkArticleForUser(models.User, models.ArticleId, models.MarkAction) error {
	return nil
}
func (m *MockDB) MarkArticlesForUser(u models.User, ids []models.ArticleId, mark models.MarkAction) (int64, error) {
	if m.OnMarkArticlesForUser != nil {
		return m.OnMarkArticlesForUser(u, ids, mark)
	}
	m.MarkedArticleIds = append(m.MarkedArticleIds, ids...)
	return int64(len(ids)), nil
}
func (m *MockDB) MarkFeedForUser(models.User, models.FeedId, models.MarkAction) (int64, error) {
	return 0, nil
}
func (m *MockDB) MarkFolderForUser(models.User, models.FolderId, models.MarkAction) (int64, error) {
	return 0, nil
}

func (m *MockDB) GetReadingActivityForUser(u models.User) ([]models.ReadingActivityBucket, error) {
	if m.OnGetReadingActivityForUser != nil {
		return m.OnGetReadingActivityForUser(u)
	}
	return nil, nil
}

func (m *MockDB) GetFeedReadActivityForUser(u models.User) ([]models.FeedReadActivityRow, error) {
	if m.OnGetFeedReadActivityForUser != nil {
		return m.OnGetFeedReadActivityForUser(u)
	}
	return nil, nil
}
func (m *MockDB) UpdateLatestTimeForFeedForUser(u models.User, feedID models.FeedId, latest time.Time) error {
	if m.OnUpdateLatestTimeForFeedForUser != nil {
		return m.OnUpdateLatestTimeForFeedForUser(u, feedID, latest)
	}
	return nil
}
func (m *MockDB) UpdateEstimatedRefreshIntervalForFeedForUser(u models.User, id models.FeedId, interval int) error {
	if m.OnUpdateEstimatedRefreshIntervalForFeedForUser != nil {
		return m.OnUpdateEstimatedRefreshIntervalForFeedForUser(u, id, interval)
	}
	return nil
}
func (m *MockDB) RenameFeedForUser(u models.User, f models.Feed) error {
	if m.OnRenameFeedForUser != nil {
		return m.OnRenameFeedForUser(u, f)
	}
	return nil
}
func (m *MockDB) UpdateFolderForFeedForUser(u models.User, feedID models.FeedId, folderID models.FolderId) error {
	if m.OnUpdateFolderForFeedForUser != nil {
		return m.OnUpdateFolderForFeedForUser(u, feedID, folderID)
	}
	return nil
}
func (m *MockDB) GetFolderChildrenForUser(models.User, models.FolderId) ([]models.FolderId, error) {
	return nil, nil
}
func (m *MockDB) GetAllFoldersForUser(u models.User) ([]models.Folder, error) {
	if m.OnGetAllFoldersForUser != nil {
		return m.OnGetAllFoldersForUser(u)
	}
	return nil, nil
}

func (m *MockDB) GetFeedForUser(u models.User, feedID models.FeedId) (models.Feed, error) {
	if m.OnGetFeedForUser != nil {
		return m.OnGetFeedForUser(u, feedID)
	}
	return models.Feed{}, sql.ErrNoRows
}

func (m *MockDB) GetFeedByUrlForUser(u models.User, url string) (models.Feed, error) {
	if m.OnGetFeedByUrlForUser != nil {
		return m.OnGetFeedByUrlForUser(u, url)
	}
	return models.Feed{}, sql.ErrNoRows
}

func (m *MockDB) GetFolderForUser(u models.User, folderID models.FolderId) (models.Folder, error) {
	if m.OnGetFolderForUser != nil {
		return m.OnGetFolderForUser(u, folderID)
	}
	return models.Folder{}, sql.ErrNoRows
}

func (m *MockDB) GetRootFolderForUser(u models.User) (models.Folder, error) {
	if m.OnGetRootFolderForUser != nil {
		return m.OnGetRootFolderForUser(u)
	}
	return models.Folder{}, sql.ErrNoRows
}

func (m *MockDB) GetAllFeedsForUser(u models.User) ([]models.Feed, error) {
	if m.OnGetAllFeedsForUser != nil {
		return m.OnGetAllFeedsForUser(u)
	}
	return nil, nil
}

func (m *MockDB) GetFeedsInFolderForUser(models.User, models.FolderId) ([]models.Feed, error) {
	return nil, nil
}
func (m *MockDB) GetFeedsPerFolderForUser(u models.User) (map[models.FolderId][]models.FeedId, error) {
	if m.OnGetFeedsPerFolderForUser != nil {
		return m.OnGetFeedsPerFolderForUser(u)
	}
	return nil, nil
}
func (m *MockDB) GetFolderFeedTreeForUser(models.User) (*models.Folder, error) {
	return nil, nil
}
func (m *MockDB) GetAllFaviconsForUser(models.User) (map[models.FeedId]string, error) {
	return nil, nil
}
func (m *MockDB) GetFaviconHashesForUser(u models.User) (map[models.FeedId]string, error) {
	if m.OnGetFaviconHashesForUser != nil {
		return m.OnGetFaviconHashesForUser(u)
	}
	return nil, nil
}
func (m *MockDB) GetFaviconByHash(hash string) (string, []byte, error) {
	if m.OnGetFaviconByHash != nil {
		return m.OnGetFaviconByHash(hash)
	}
	return "", nil, sql.ErrNoRows
}
func (m *MockDB) GetArticleMetaWithFilterForUser(u models.User, stream models.Stream, limit int, cursor models.StreamCursor) ([]models.ArticleMeta, error) {
	if m.OnGetArticleMetaWithFilterForUser != nil {
		return m.OnGetArticleMetaWithFilterForUser(u, stream, limit, cursor)
	}
	return nil, nil
}
func (m *MockDB) GetArticlesForUser(u models.User, ids []models.ArticleId) ([]models.Article, error) {
	if m.OnGetArticlesForUser != nil {
		return m.OnGetArticlesForUser(u, ids)
	}
	return nil, nil
}
func (m *MockDB) GetArticlesWithFilterForUser(models.User, models.StreamFilter, int, models.ArticleId) ([]models.Article, error) {
	return nil, nil
}
func (m *MockDB) ImportOpmlForUser(models.User, *opml.Opml) error { return nil }

// Methods with mock implementations

func (m *MockDB) UpdateFeedMetadataForUser(u models.User, feed models.Feed) error {
	m.UpdateFeedMetadataForUserCalled = true
	if m.OnUpdateFeedMetadataForUser != nil {
		return m.OnUpdateFeedMetadataForUser(u, feed)
	}
	return m.UpdateFeedMetadataForUserErr
}

func (m *MockDB) InsertFaviconForUser(u models.User, id models.FeedId, mime string, favicon []byte) error {
	m.InsertFaviconForUserCalled = true
	return m.InsertFaviconForUserErr
}

func (m *MockDB) InsertArticlesForUser(u models.User, feedID models.FeedId, articles []models.Article) (int, error) {
	if m.OnInsertArticlesForUser != nil {
		if n, err := m.OnInsertArticlesForUser(u, feedID, articles); err != nil {
			return n, err
		}
	}
	m.InsertedArticles = append(m.InsertedArticles, articles...)
	if m.ProcessItemsCalled != nil {
		for range articles {
			m.ProcessItemsCalled <- true
		}
	}
	return len(articles), nil
}

func (m *MockDB) GetArticlesForFeedForUser(u models.User, feedID models.FeedId) ([]models.Article, error) {
	if m.OnGetArticlesForFeedForUser != nil {
		return m.OnGetArticlesForFeedForUser(u, feedID)
	}
	return []models.Article{}, nil
}

func (m *MockDB) UpdateArticleParsedContentForUser(u models.User, articleID models.ArticleId, parsed string) error {
	if m.OnUpdateArticleParsedContentForUser != nil {
		return m.OnUpdateArticleParsedContentForUser(u, articleID, parsed)
	}
	return nil
}
