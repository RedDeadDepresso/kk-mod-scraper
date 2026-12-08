package scrapers

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const testTelegramLinks = `{
  "updated_at": "2026-12-07T00:00:00Z",
  "chats": {"koikatu_share": {"last_message_id": 200}, "koikatunews": {"last_message_id": 50}},
  "links": {
    "` + testMegaFolder + `": {"url": "` + testMegaFolder + `", "service": "mega",
      "sightings": [{"chat": "koikatu_share", "message_id": 100, "date": "2026-01-01T00:00:00Z"}]},
    "` + testMegaFolder2 + `": {"url": "` + testMegaFolder2 + `", "service": "mega",
      "sightings": [{"chat": "koikatunews", "message_id": 40, "date": "2026-02-01T00:00:00Z"},
                    {"chat": "koikatu_share", "message_id": 150, "date": "2026-03-01T00:00:00Z"}]},
    "` + testGofile + `": {"url": "` + testGofile + `", "service": "gofile",
      "sightings": [{"chat": "koikatu_share", "message_id": 120, "date": "2026-01-15T00:00:00Z"}]}
  }
}`

func writeTelegramLinks(t *testing.T, content string) *telegramLinksFileData {
	t.Helper()
	p := filepath.Join(t.TempDir(), "telegram_links.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := loadTelegramLinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestFileTelegramLinks(t *testing.T) {
	data := writeTelegramLinks(t, testTelegramLinks)
	path := writeTestConfig(t, `{"groups":[{"name":"manual","links":["`+testMegaFolder+`"]}]}`)

	added, err := fileTelegramLinks(path, forumMega, data, false)
	if err != nil || added != 1 { // folder 1 is in the manual group already; the gofile is not a mega link
		t.Fatalf("added=%d err=%v, want 1", added, err)
	}
	cfg, _ := loadHostedConfig(path)
	g := cfg.Groups[1]
	if g.Source != telegramLinksSource || len(g.Links) != 1 || g.Links[0] != testMegaFolder2 || !g.scraped() {
		t.Fatalf("group = %+v", g)
	}
	if g.NewestMessages["koikatu_share"] != 200 || g.NewestMessages["koikatunews"] != 50 {
		t.Errorf("newest_messages = %v", g.NewestMessages)
	}

	// A purged link must not come back...
	g.Links = nil
	if err := cfg.save(path); err != nil {
		t.Fatal(err)
	}
	if added, _ = fileTelegramLinks(path, forumMega, data, false); added != 0 {
		t.Errorf("purged link re-added: %d", added)
	}
	// ...unless everything is re-read,
	if added, _ = fileTelegramLinks(path, forumMega, data, true); added != 1 {
		t.Errorf("-full added=%d, want 1", added)
	}
	// or the link is posted again in a newer message, or a chat is new to the file.
	cfg, _ = loadHostedConfig(path)
	cfg.Groups[1].Links = nil
	_ = cfg.save(path)
	data.Links[testMegaFolder2] = telegramLink{URL: testMegaFolder2, Sightings: []telegramSighting{{Chat: "koikatu_share", MessageID: 210, Date: "2026-04-01T00:00:00Z"}}}
	if added, _ = fileTelegramLinks(path, forumMega, data, false); added != 1 {
		t.Errorf("new sighting added=%d, want 1", added)
	}
	data.Links[testMegaFolder2] = telegramLink{URL: testMegaFolder2, Sightings: []telegramSighting{{Chat: "brandnew", MessageID: 3, Date: "2026-04-02T00:00:00Z"}}}
	cfg, _ = loadHostedConfig(path)
	cfg.Groups[1].Links = nil
	_ = cfg.save(path)
	if added, _ = fileTelegramLinks(path, forumMega, data, false); added != 1 {
		t.Errorf("new chat added=%d, want 1", added)
	}
	// Other hosts only get their own links.
	gpath := writeTestConfig(t, `{"groups":[{"name":"manual","links":[]}]}`)
	if added, _ = fileTelegramLinks(gpath, forumGofile, data, true); added != 1 { // only the gofile link, not the mega ones
		t.Errorf("gofile added=%d, want 1", added)
	}
}

func TestFileTelegramLinksLeavesUnchangedConfigAlone(t *testing.T) {
	data := writeTelegramLinks(t, testTelegramLinks)
	path := writeTestConfig(t, `{"groups":[{"name":"x","links":[]}]}`)
	if _, err := fileTelegramLinks(path, forumGofile, data, false); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if added, err := fileTelegramLinks(path, forumGofile, data, false); err != nil || added != 0 {
		t.Fatal(added, err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Error("an unchanged config was rewritten")
	}
}

func TestRunTelegramLinksDownloadsAndFilesLinks(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "tg")
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"mega", "gofile"} {
		writeTestProfiles(t, filepath.Join(cfgDir, k+".json"), `{"groups":[{"name":"manual","links":[]}]}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(testTelegramLinks))
	}))
	defer srv.Close()
	args := []string{"-telegram-links-dir", cacheDir, "-config-dir", cfgDir, "-telegram-links-url", srv.URL}

	added, failures := RunTelegramLinks(args, []string{"mega", "gofile"})
	if added != 3 || failures != 0 { // two mega folders and one gofile
		t.Fatalf("added=%d failures=%d, want 3 and 0", added, failures)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, telegramLinksFile)); err != nil {
		t.Errorf("telegram_links.json was not downloaded: %v", err)
	}
	if added, _ = RunTelegramLinks(append(args, "-full"), []string{"gofile"}); added != 0 {
		t.Errorf("already filed, added=%d", added)
	}
}

func TestLoadTelegramLinksRejectsGarbage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.json")
	if err := os.WriteFile(p, []byte(`{"foo": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTelegramLinks(p); err == nil {
		t.Error("a file without links must be rejected")
	}
}
