package models

import (
	"fmt"
	log "github.com/jrupac/goliath/logging"
	"github.com/jrupac/goliath/utils"
	"golang.org/x/crypto/sha3"
	"time"
)

// ArticleMeta return only some metadata fields for a single article.
type ArticleMeta struct {
	ID     ArticleId
	FeedID FeedId
	Date   time.Time
}

// Article is a single fetched article. Its folder is its feed's.
type Article struct {
	// Primary key
	ID     ArticleId
	FeedID FeedId
	// Data fields
	Title     string
	Summary   string
	Content   string
	Parsed    string
	Link      string
	Read      bool
	Saved     bool
	Date      time.Time
	Retrieved time.Time
	// Metadata
	SyntheticDate bool
}

// Hash returns a SHA256 hash of this object.
func (a Article) Hash() string {
	h := sha3.New256()
	h.Write([]byte(a.Title))
	h.Write([]byte(a.Summary))
	h.Write([]byte(a.Content))
	h.Write([]byte(a.Parsed))
	h.Write([]byte(a.Link))
	if !a.SyntheticDate {
		h.Write([]byte(a.Date.String()))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// GetContents tries to return a non-empty content field for this article.
func (a Article) GetContents(serveParsed bool) string {
	var content string
	if serveParsed && a.Parsed != "" {
		log.V(2).Infof("Serving parsed content for title: %s", a.Title)
		content = a.Parsed
	} else if a.Content != "" {
		// The "content" field usually has more text but is not always set.
		content = a.Content
	} else {
		content = a.Summary
	}
	return content
}

func (a Article) String() string {
	// Substring length to print out for string fields
	n := 100

	return fmt.Sprintf(
		"\nArticle{Feed:%d, ID:%d, Link:\"%s\", Title:\"%s\"}",
		a.FeedID, a.ID, a.Link, utils.Substring(a.Title, n))
}
