package scrapers

// Collects Mega, Google Drive, Pixeldrain, Dropbox, MediaFire, Catbox and Gofile links from the
// Telegram links that kk-author-scraper found in its chats, and files them in the config of the
// folder scrapers (config/mega.json, ...), like the Bepis (bepis.go) and pixiv (pixivprofiles.go)
// collectors.
//
//  1. the links are NOT read from Telegram here: kk-author-scraper does that and publishes them
//     in data/telegram_links.json of its repository:
//
//     {"updated_at": "...",
//     "chats": {"koikatu_share": {"last_message_id": 18120, "updated_at": "..."}},
//     "links": {"<url>": {"url": "<url>", "service": "gofile",
//     "sightings": [{"chat": "koikatu_share", "message_id": 123, "topic": 5, "date": "..."}]}}}
//
//     That file is downloaded at the start of every run to cache/telegram-links/telegram_links.json
//     here (not committed, see .gitignore). If the download fails, the copy of an earlier run is
//     used when there is one;
//  2. per config, a group with "source": "telegram-links" holds these links. It is created when
//     missing and maintained automatically: links that lead to no mods are purged by the indexer
//     (hosted.go);
//  3. "newest_messages" in that group says, per chat, how far the links were read (the highest
//     message id). Only links with a sighting in a newer message are read, so a link that was
//     purged is not added and probed again every run, and a chat that is new to kk-author-scraper
//     is read from its first message. -full reads every link again.
//
// Links go through the same finders as the forum scraper (forum.go), so they come out canonical
// and a folder that is already in the config, in any group, is not added twice. The "service" of
// a link is not needed: every link is offered to the finder of the host being filed.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// telegramLinksURL is where kk-author-scraper publishes the links. A variable so that tests can
// point it at a fake server.
var telegramLinksURL = "https://raw.githubusercontent.com/RedDeadDepresso/kk-author-scraper/refs/heads/main/data/telegram_links.json"

const (
	telegramLinksSource = "telegram-links" // name and "source" of the config group
	defaultTelegramDir  = "cache/telegram-links"
	telegramLinksFile   = "telegram_links.json"
)

// telegramSighting is one place a link was posted.
type telegramSighting struct {
	Chat      string `json:"chat"`
	MessageID int    `json:"message_id"`
	Date      string `json:"date"`
}

type telegramLink struct {
	URL       string             `json:"url"`
	Service   string             `json:"service"`
	Sightings []telegramSighting `json:"sightings"`
}

// telegramLinksFileData is the telegram_links.json of kk-author-scraper (what is needed here).
type telegramLinksFileData struct {
	Chats map[string]struct {
		LastMessageID int `json:"last_message_id"`
	} `json:"chats"`
	Links map[string]telegramLink `json:"links"`
}

// loadTelegramLinks reads the file (a missing file is an empty set).
func loadTelegramLinks(path string) (*telegramLinksFileData, error) {
	d := &telegramLinksFileData{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, d); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if d.Links == nil && d.Chats == nil {
		return nil, fmt.Errorf("parse %s: not a telegram_links.json (no \"links\")", path)
	}
	return d, nil
}

// fileTelegramLinks adds the links of the file to the telegram-links group of one config: every
// link seen in a message newer than the group's newest_messages of that chat (all links if
// full). Returns how many links were added.
func fileTelegramLinks(path string, kind forumKind, data *telegramLinksFileData, full bool) (added int, err error) {
	cfg, err := loadHostedConfig(path)
	if err != nil {
		return 0, err
	}
	g, created := cfg.sourceGroup(telegramLinksSource)

	known := map[string]bool{}
	for _, l := range cfg.allLinks() {
		if id, err := kind.id(l); err == nil {
			known[id] = true
		}
	}

	// where the previous run stopped, and where this one stops
	from := map[string]int{}
	if !full {
		for chat, n := range g.NewestMessages {
			from[chat] = n
		}
	}
	newest := map[string]int{}
	for chat, n := range g.NewestMessages {
		newest[chat] = n
	}
	bump := func(chat string, n int) {
		if n > newest[chat] {
			newest[chat] = n
		}
	}
	for chat, c := range data.Chats {
		bump(chat, c.LastMessageID)
	}

	// the config grows in the order the links were posted: by their first fresh sighting
	type fresh struct {
		url  string
		date string
		msg  int
	}
	var todo []fresh
	for key, l := range data.Links {
		raw := l.URL
		if raw == "" {
			raw = key
		}
		isNew := false
		f := fresh{url: raw}
		for _, s := range l.Sightings {
			bump(s.Chat, s.MessageID)
			if s.MessageID > from[s.Chat] {
				if !isNew || s.Date < f.date {
					f.date, f.msg = s.Date, s.MessageID
				}
				isNew = true
			}
		}
		if isNew {
			todo = append(todo, f)
		}
	}
	sort.Slice(todo, func(i, j int) bool {
		if todo[i].date != todo[j].date {
			return todo[i].date < todo[j].date
		}
		return todo[i].url < todo[j].url
	})

	for _, f := range todo {
		for _, link := range kind.linksIn([]string{f.url}) {
			lid, err := kind.id(link)
			if err != nil || known[lid] {
				continue
			}
			known[lid] = true
			g.Links = append(g.Links, link)
			added++
			slog.Debug("New link", "source", kind.name, "group", g.Name, "link", link, "message", f.msg)
		}
	}

	if !created && added == 0 && sameInts(newest, g.NewestMessages) {
		return 0, nil // nothing changed; leave the file alone
	}
	if len(newest) > 0 {
		g.NewestMessages = newest
	}
	if err := cfg.save(path); err != nil {
		return 0, fmt.Errorf("could not save the config: %w", err)
	}
	return added, nil
}

func sameInts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// RunTelegramLinks downloads the Telegram links collected by kk-author-scraper and files them in
// the configs of the given kinds (names of sources: "mega", "drive", ...; nil = all). It returns
// how many links were added and how many things failed (the download, a config that can't be
// read or written). args are command-line style flags (nil = defaults).
func RunTelegramLinks(args []string, kinds []string) (added, failures int) {
	fs := flag.NewFlagSet("telegram-links", flag.ExitOnError)
	cacheDir := fs.String("telegram-links-dir", defaultTelegramDir, "where telegram_links.json, the downloaded links, is kept")
	linksURL := fs.String("telegram-links-url", telegramLinksURL, "where to download telegram_links.json from (kk-author-scraper's data)")
	configDir := fs.String("config-dir", "config", "folder with the <source>.json configs the links are added to")
	full := fs.Bool("full", false, "read every link again, not only the new ones")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cachePath := filepath.Join(*cacheDir, telegramLinksFile)
	err := downloadFile(ctx, *linksURL, cachePath, func(p string) error {
		_, err := loadTelegramLinks(p)
		return err
	})
	if err != nil {
		// Still file the links we have, if an earlier run left a copy.
		slog.Error("Could not download the Telegram links", "url", *linksURL, "err", err)
		failures++
	} else {
		slog.Info("Telegram links downloaded", "path", cachePath)
	}
	data, err := loadTelegramLinks(cachePath)
	if err != nil {
		slog.Error("Could not read the Telegram links", "path", cachePath, "err", err)
		return 0, failures + 1
	}
	if len(data.Links) == 0 {
		return 0, failures
	}
	slog.Info("Telegram links", "count", len(data.Links))

	want := map[string]bool{}
	if len(kinds) == 0 {
		for name := range bepisKinds {
			want[name] = true
		}
	}
	for _, k := range kinds {
		want[strings.TrimSpace(k)] = true
	}
	names := make([]string, 0, len(bepisKinds))
	for name := range bepisKinds {
		if want[name] {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		path := filepath.Join(*configDir, name+".json")
		n, err := fileTelegramLinks(path, bepisKinds[name], data, *full)
		if err != nil {
			slog.Error("Could not file the Telegram links", "source", name, "config", path, "err", err)
			failures++
			continue
		}
		slog.Info("Telegram links filed", "source", name, "added", n)
		added += n
	}
	return added, failures
}
