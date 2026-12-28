package fetch

import (
	"bytes"
	"flag"
	"image"
	"image/png"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/arbovm/levenshtein"
	"github.com/jrupac/goliath/cache"
	log "github.com/jrupac/goliath/logging"
	"github.com/jrupac/goliath/models"
	"github.com/jrupac/rss/v2"
	"github.com/kljensen/snowball"
	"github.com/mat/besticon/v3/besticon"
	"golang.org/x/image/draw"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

const (
	cacheEndpoint = "cache"
)

var (
	proxyInsecureImages = flag.Bool("proxyInsecureImages", false, "If true, image 'src' attributes are rewritten to be reverse proxied over HTTPS.")
	proxySecureImages   = flag.Bool("proxySecureImages", false, "If true, also rewritten images served over HTTPS to a proxy server.")
	proxyUrlBase        = flag.String("proxyUrlBase", "", "Base URL to reverse image proxy server.")
)

// ImageProxyingEnabled reports whether image URLs are being rewritten to point
// at the proxy.
func ImageProxyingEnabled() bool {
	return *proxyInsecureImages || *proxySecureImages
}

func processItem(feed *models.Feed, item *rss.Item) models.Article {
	title := item.Title
	// An empty title can cause rendering problems and just looks wrong when
	// being displayed, so rewrite.
	if title == "" {
		title = "(Untitled)"
	}

	// Try `item.Content` and `item.Summary` to see if they have any values
	contents := item.Content
	if contents == "" {
		contents = item.Summary
	}

	parsed := ""

	// Relative references in the content resolve against the item's own base,
	// which the feed may set per item, and failing that against the site.
	base := item.BaseURL
	if base == "" {
		base = feed.Link
	}

	if item.Enclosures != nil {
		for _, enc := range item.Enclosures {
			if strings.HasPrefix(enc.Type, "image") && enc.URL != "" {
				finalEncUrl := processImageUrl(base, enc.URL)
				contents = prependMediaToHtml(finalEncUrl, contents)
			}
		}
	}

	if *sanitizeHTML {
		title = bluemondayTitlePolicy.Sanitize(title)
		contents = bluemondayBodyPolicy.Sanitize(contents)
		parsed = bluemondayBodyPolicy.Sanitize(parsed)
	}

	contents = ProcessHTMLContent(base, contents)

	syntheticDate := false
	retrieved := time.Now()
	var date time.Time
	if !item.Date.IsZero() {
		date = item.Date
	} else {
		log.Warningf("could not find date for item in %s", feed)
		date = retrieved
		syntheticDate = true
	}

	// The item's link is already absolute, and empty for an item that names
	// none.
	return models.Article{
		FeedID:        feed.ID,
		Title:         title,
		Summary:       contents,
		Content:       contents,
		Parsed:        parsed,
		Link:          alternateLink(item.Links),
		Date:          date,
		Read:          item.Read,
		Saved:         false,
		Retrieved:     retrieved,
		SyntheticDate: syntheticDate,
	}
}

// faviconSize is the width and height favicons are normalized to. Clients draw
// favicons at a range of sizes, some well above the smallest, and on screens of
// several pixels per point; this leaves room for all of that while keeping each
// image to a few kilobytes, since a client fetches every one a user has.
const faviconSize = 64

// maybeResizeImage returns the favicon to store for a feed: the image as
// fetched, or normalized to a faviconSize PNG when normalization is enabled.
func maybeResizeImage(feedId models.FeedId, bi besticon.Icon, i *image.Image) (ip imagePair) {
	ip = imagePair{feedId, "image/" + bi.Format, bi.ImageData}

	if *normalizeFavicons {
		normalized, err := normalizeFavicon(*i)
		if err != nil {
			log.Warningf("failed to encode image as PNG: %s", err)
			return
		}
		ip = imagePair{feedId, "image/png", normalized}
	}

	return
}

// normalizeFavicon scales an image to faviconSize square and encodes it as PNG.
//
// The result depends only on the image, so feeds whose sites use the same icon
// end up storing the same bytes, which is what lets them share a URL.
func normalizeFavicon(img image.Image) ([]byte, error) {
	resized := image.NewNRGBA(image.Rect(0, 0, faviconSize, faviconSize))
	draw.CatmullRom.Scale(resized, resized.Rect, img, img.Bounds(), draw.Over, nil)

	var buff bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buff, resized); err != nil {
		return nil, err
	}
	return buff.Bytes(), nil
}

// getAbsoluteUrl takes a feed link and an input URL string, and returns an
// absolute URL string.
func getAbsoluteUrl(feedLink, inputUrlStr string) string {
	feedLink = strings.TrimSpace(feedLink)
	if strings.HasPrefix(inputUrlStr, "#") {
		return inputUrlStr
	}

	base, err := url.Parse(feedLink)
	if err != nil {
		log.Warningf("could not parse feed link %s: %s", feedLink, err)
	}

	inputUrl, err := url.Parse(inputUrlStr)
	if err != nil {
		log.Warningf("could not parse url %s: %s", inputUrlStr, err)
		return inputUrlStr
	}

	if base != nil && inputUrl != nil {
		return base.ResolveReference(inputUrl).String()
	}
	return inputUrlStr
}

// processImageUrl takes a feed link and an image URL, makes the image URL
// absolute, and then rewrites it to use the image proxy if configured.
func processImageUrl(feedLink, imageUrl string) string {
	// 1. Make URL absolute
	absUrlStr := getAbsoluteUrl(feedLink, imageUrl)

	// 2. Rewrite to proxy
	if !*proxyInsecureImages {
		return absUrlStr
	}

	imgUrl, err := url.Parse(absUrlStr)
	if err != nil {
		log.Warningf("while parsing img src %s: %s", absUrlStr, err)
		return absUrlStr
	}

	if imgUrl.Scheme == "https" && !*proxySecureImages {
		return absUrlStr
	}

	// Signed so that the proxy will fetch it. A URL that cannot be signed is
	// left pointing at the origin rather than rewritten into one the proxy
	// would refuse, which would break the image either way but hide why.
	proxied := cache.SignedImageURL(*proxyUrlBase, cacheEndpoint, absUrlStr)
	if proxied == "" {
		return absUrlStr
	}

	log.V(2).Infof("Rewritten URL: %s", proxied)
	return proxied
}

// ProcessHTMLContent parses the given string as HTML, searches for
// image source URLs, makes them absolute if they are relative, and then rewrites
// them to point at the reverse image proxy. Also replaces relative URLs in <a> tags.
func ProcessHTMLContent(baseURL string, s string) string {
	// If we get an empty string, don't try to parse it. Doing so and then
	// re-rendering will produce a non-empty but semantically empty HTML document.
	if s == "" {
		return s
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(s))
	if err != nil {
		log.Warningf("while parsing HTML: %s", err)
		return s
	}

	// Rewrite relative URLs in img.src
	doc.Find("img").Each(func(i int, s *goquery.Selection) {
		for _, attr := range s.Nodes[0].Attr {
			if attr.Key == "src" {
				finalUrl := processImageUrl(baseURL, attr.Val)
				s.SetAttr(attr.Key, finalUrl)
			}
		}
	})

	// Rewrite relative URLs in a.href
	doc.Find("a").Each(func(i int, s *goquery.Selection) {
		for _, attr := range s.Nodes[0].Attr {
			if attr.Key == "href" {
				finalUrl := getAbsoluteUrl(baseURL, attr.Val)
				s.SetAttr(attr.Key, finalUrl)
			}
		}
	})

	resp, err := doc.Html()
	if err != nil {
		log.Warningf("while rendering rewritten HTML: %s", err)
		return s
	}

	return resp
}

// extractTextFromHtmlUnsafe parses the given string as an HTML document and returns
// the combined text from the doc. On parse error, returns the original string.
// This function does not perform any sanitization and the output may contain
// unexpected text from script tags, etc.
func extractTextFromHtmlUnsafe(s string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(s))
	if err != nil {
		log.Warningf("while parsing HTML: %s", err)
		return s
	}

	return doc.Text()
}

// prependMediaToHtml prepends the image included in the RSS enclosure to the
// HTML content specified. It only prepends if there are no images already in
// the content, avoiding duplicates when feeds include the same image in both
// <enclosure> and <content:encoded>.
func prependMediaToHtml(imgSrc string, s string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(s))
	if err != nil {
		log.Warningf("while parsing HTML: %s", err)
		return s
	}

	// Only prepend if there are no images already in the content.
	// This avoids duplicates when the content already has the image (e.g.,
	// Engadget has the same image in <enclosure> and in <content:encoded>
	// but at different sizes — we trust the content's version).
	hasImages := false
	doc.Find("img").Each(func(_ int, sel *goquery.Selection) {
		if src, exists := sel.Attr("src"); exists && src != "" {
			hasImages = true
		}
	})
	if hasImages {
		return s
	}

	// TODO: Consider prepending other kinds of media too (audio, video).
	imgNode := &html.Node{
		Type:     html.ElementNode,
		Data:     "img",
		DataAtom: atom.Img,
		Attr: []html.Attribute{
			{Key: "src", Val: imgSrc},
		},
	}

	doc.Find("body").First().PrependNodes(imgNode)

	resp, err := doc.Html()
	if err != nil {
		log.Warningf("while rendering rewritten HTML: %s", err)
		return s
	}

	return resp
}

// stemWord returns the stemmed version of the word in English using the Porter
// Stemming algorithm.
func stemWord(s string) string {
	ret := s

	// Filter out some punctuation and other marks. Do not include a single quote
	// since stemming should usually handle that.
	reg, err := regexp.Compile(`[.,!?():;"]`)
	if err != nil {
		return ret
	}
	ret = reg.ReplaceAllString(ret, "")

	stemmed, _ := snowball.Stem(ret, "english", true)
	return stemmed
}

// maybeMuteArticle returns true if any of the article's title or contents
// match any of the muted words.
func maybeMuteArticle(a models.Article, muteWords []string, unmuteFeeds []models.FeedId) bool {
	muteWordMap := make(map[string]string)

	// If the feed of the article is an unmuted feed, never mute it.
	for _, feedId := range unmuteFeeds {
		if feedId == a.FeedID {
			log.Infof("Not filtering article due to unmuted feed %d: %s", feedId, a.String())
			return false
		}
	}

	for _, word := range muteWords {
		muteWordMap[stemWord(word)] = word
	}

	textWords := strings.Fields(extractTextFromHtmlUnsafe(a.Title))
	textWords = append(textWords, strings.Fields(extractTextFromHtmlUnsafe(a.Summary))...)
	textWords = append(textWords, strings.Fields(extractTextFromHtmlUnsafe(a.Content))...)

	for _, textWord := range textWords {
		if muteWord, ok := muteWordMap[stemWord(textWord)]; ok {
			log.Infof(
				"Filtering article due to muted word \"%s\" -> \"%s\": %s",
				muteWord, textWord, a.String())
			return true
		}
	}
	return false
}

// maybeMuteArticleByRegex returns true if any of the compiled regexes match
// the article's title, summary, or content.
func maybeMuteArticleByRegex(a models.Article, regexes []*regexp.Regexp) bool {
	if len(regexes) == 0 {
		return false
	}

	titleText := extractTextFromHtmlUnsafe(a.Title)
	summaryText := extractTextFromHtmlUnsafe(a.Summary)
	contentText := extractTextFromHtmlUnsafe(a.Content)

	for _, r := range regexes {
		if r.MatchString(titleText) || r.MatchString(summaryText) || r.MatchString(contentText) {
			log.Infof("Filtering article due to feed regex %q: %s", r.String(), a.String())
			return true
		}
	}

	return false
}

func getSimilarExistingArticles(articles []models.Article, a models.Article) ([]models.ArticleId, []models.ArticleId) {
	var unreadIds, readIds []models.ArticleId

	isSimilar := func(o models.Article, n models.Article) bool {
		// Articles are matched by link, which an item need not have. Two that
		// lack one are not the same article for lacking it.
		if o.Link == "" || o.Link != n.Link {
			return false
		}

		if *strictDedup {
			return true
		}

		editDistPercent := func(base string, comp string) float64 {
			return float64(levenshtein.Distance(base, comp)) / float64(len(base))
		}

		distTitle := editDistPercent(o.Title, a.Title)
		distSummary := editDistPercent(o.Summary, a.Summary)

		return distTitle < *maxEditDedup && distSummary < *maxEditDedup
	}

	for _, old := range articles {
		if isSimilar(old, a) {
			if old.Read {
				readIds = append(readIds, old.ID)
			} else {
				unreadIds = append(unreadIds, old.ID)
			}
		}
	}

	return unreadIds, readIds
}

// ResignProxiedImageUrls re-signs image proxy URLs already present in stored
// content, returning the rewritten content and how many URLs it signed.
//
// Content stored before proxy URLs were signed names targets the proxy will now
// refuse, which shows up as a broken image in an article that used to render.
// Signing is a pure function of the target and the key, so those URLs can be
// brought up to date in place rather than waiting for the articles to age out.
//
// The proxy base is taken from the current configuration rather than from the
// stored URL, so content written while pointing somewhere else is corrected at
// the same time.
func ResignProxiedImageUrls(content string) (string, int) {
	if content == "" {
		return content, 0
	}

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(content))
	if err != nil {
		log.Warningf("while parsing stored content for re-signing: %s", err)
		return content, 0
	}

	signed := 0
	doc.Find("img").Each(func(_ int, s *goquery.Selection) {
		src, ok := s.Attr("src")
		if !ok {
			return
		}

		target, ok := proxiedTarget(src)
		if !ok {
			return
		}

		rewritten := cache.SignedImageURL(*proxyUrlBase, cacheEndpoint, target)
		if rewritten == "" || rewritten == src {
			return
		}

		s.SetAttr("src", rewritten)
		signed++
	})

	if signed == 0 {
		return content, 0
	}

	out, err := doc.Html()
	if err != nil {
		log.Warningf("while rendering re-signed content: %s", err)
		return content, 0
	}
	return out, signed
}

// proxiedTarget reports the URL a proxy link points at, and whether the link is
// one at all.
func proxiedTarget(src string) (string, bool) {
	parsed, err := url.Parse(src)
	if err != nil {
		return "", false
	}

	// Matched on the path alone so that a link written while the proxy was
	// served from a different address is still recognized as one.
	if strings.TrimPrefix(parsed.Path, "/") != cacheEndpoint {
		return "", false
	}

	target := parsed.Query().Get("url")
	if target == "" {
		return "", false
	}
	return target, true
}
