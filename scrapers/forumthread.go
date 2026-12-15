package scrapers

// Reads a whole forum thread page by page (oldest first) and collects the file hosting links of
// its posts: Mega, Google Drive, Pixeldrain, Dropbox, MediaFire, Catbox and Gofile. Unlike the
// forum search (forum.go), which only sees what the search index returns, this visits every post
// of the thread, so no link is missed. It is how the card sharing thread and the mod search
// thread of kknow.cc are scraped:
//
//	{ "name": "card sharing thread",
//	  "thread": "https://kknow.cc/threads/illusion-koikatu-card-sharing-request-thread-2-0-restart.6",
//	  "thread_page": 412, "thread_last_post": 97927, "links": [ ... ] }
//
// A group with a "thread" URL is filled by this scraper, tidied up by the indexer like a searched
// group (links that lead to no mods are purged), and its links are deduplicated against every
// other group of the config.
//
// Incremental: "thread_page" is the last page that was read completely. The next run starts one
// page before it (the last page may have been partial, and deleted posts shift posts to earlier
// pages). -thread-full starts at page 1 again. On an error the progress made so far is kept: the
// page counter only moves over pages that were read.
//
// The seven config files are scraped one after the other, but a thread page is downloaded once:
// its links are extracted for every kind of host and kept in memory for the next config.
//
// Links inside quotes are ignored (they belong to somebody else's post, which is read itself).
// The KKNOW_COOKIE of forum.go is used here too.

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

var (
	threadPageSuffixRe = regexp.MustCompile(`/page-\d+/?$`)
	threadPostKeyRe    = regexp.MustCompile(`^post-(\d+)$`)

	// every kind of link, so a page is parsed once for all of them
	allForumKinds = []forumKind{forumMega, forumDrive, forumPixeldrain, forumDropbox, forumMediaFire, forumCatbox, forumGofile}
)

// threadPost is one post of a thread page and its links, by kind of host.
type threadPost struct {
	ID    int
	Links map[string][]string // forumKind.name -> canonical links, in order of appearance
}

// threadPageResult is a downloaded thread page. An error is kept too, so the next config does
// not hammer a page that just failed.
type threadPageResult struct {
	Posts []threadPost
	Total int // pages of the thread (0 = the page does not say)
	Err   error
}

// normalizeThreadURL turns "https://kknow.cc/threads/x.1854/page-3" and "…/x.1854/" into
// "https://kknow.cc/threads/x.1854".
func normalizeThreadURL(raw string) (string, error) {
	base := threadPageSuffixRe.ReplaceAllString(strings.TrimRight(strings.TrimSpace(raw), "/"), "")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("not a valid thread URL: %q", raw)
	}
	return base, nil
}

// parseThreadPosts reads the posts of a XenForo 2 thread page in page order, with their links.
func parseThreadPosts(doc *goquery.Document) []threadPost {
	var out []threadPost
	for _, p := range parsePosts(doc) {
		m := threadPostKeyRe.FindStringSubmatch(p.Key)
		if m == nil {
			continue
		}
		id, _ := strconv.Atoi(m[1])
		tp := threadPost{ID: id, Links: map[string][]string{}}
		for _, k := range allForumKinds {
			if l := k.postLinksIn(p.Cands); len(l) > 0 {
				tp.Links[k.name] = l
			}
		}
		out = append(out, tp)
	}
	return out
}

// threadTotalPages reads the number of pages of the thread (0 when the page shows none).
func threadTotalPages(doc *goquery.Document) int {
	if v, ok := doc.Find("input.js-pageJumpPage").First().Attr("max"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	best := 0
	doc.Find(".pageNav-main .pageNav-page a").Each(func(_ int, s *goquery.Selection) {
		if n, err := strconv.Atoi(strings.TrimSpace(s.Text())); err == nil && n > best {
			best = n
		}
	})
	return best
}

// threadPage downloads (or recalls) one page of a thread.
func (s *forumScraper) threadPage(base string, page int) *threadPageResult {
	key := base + "#" + strconv.Itoa(page)
	if r, ok := s.threadPages[key]; ok {
		return r
	}
	if s.threadPages == nil {
		s.threadPages = map[string]*threadPageResult{}
	}
	r := &threadPageResult{}
	s.threadPages[key] = r
	doc, _, err := s.client.do(http.MethodGet, fmt.Sprintf("%s/page-%d", base, page), nil)
	if err != nil {
		r.Err = fmt.Errorf("thread page %d: %w", page, err)
		return r
	}
	r.Posts = parseThreadPosts(doc)
	r.Total = threadTotalPages(doc)
	if len(r.Posts) == 0 {
		// login wall, challenge page or a layout change: don't record anything
		r.Err = fmt.Errorf("thread page %d has no posts (a login may be needed: see %s; or the layout changed)", page, forumCookieEnv)
	}
	return r
}

// scrapeThreadGroup adds the links of kind found in the thread of g to the group. known is the
// set of ids already in the config (it is updated). It returns how many links were added.
func (s *forumScraper) scrapeThreadGroup(g *linkGroup, kind forumKind, known map[string]bool) (added int, err error) {
	base, err := normalizeThreadURL(g.Thread)
	if err != nil {
		return 0, err
	}
	start := 1
	if !s.threadFull && g.ThreadPage > 1 {
		start = g.ThreadPage - 1
	}
	slog.Info("Reading the thread", "source", kind.name, "group", g.Name, "thread", base, "start_page", start)

	total, pages := 0, 0
	for page := start; total == 0 || page <= total; page++ {
		if s.threadMaxPages > 0 && pages >= s.threadMaxPages {
			slog.Info("Thread page limit reached; the rest follows next run", "group", g.Name, "max_pages", s.threadMaxPages)
			break
		}
		r := s.threadPage(base, page)
		if r.Err != nil {
			return added, r.Err
		}
		if r.Total > 0 {
			total = max(total, r.Total)
		} else if total == 0 {
			total = page
		}
		for _, p := range r.Posts {
			for _, link := range r.postLinks(p, kind) {
				id, err := kind.id(link)
				if err != nil || known[id] {
					continue
				}
				known[id] = true
				g.Links = append(g.Links, link)
				added++
				slog.Info("New link", "source", kind.name, "group", g.Name, "link", link, "post", fmt.Sprintf("%s/post-%d", base, p.ID))
			}
			g.ThreadLastPost = max(g.ThreadLastPost, p.ID)
		}
		g.ThreadPage = min(page, total)
		pages++
	}
	return added, nil
}

func (r *threadPageResult) postLinks(p threadPost, kind forumKind) []string { return p.Links[kind.name] }
