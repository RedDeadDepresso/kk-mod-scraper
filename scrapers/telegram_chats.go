package scrapers

// GUID index for zipmods posted in Telegram chats (channels and groups), using gotd/td.
//
// This is not the koikatsucards.com scraper in telegram.go (that one only copies an existing
// index); it reads the chats themselves, so it works for chats nobody has indexed.
//
// How it works, per chat listed in config/telegram.json:
//  1. messages.search (the "documents" filter, with the name queries ".zip" and ".zipmod", which
//     Telegram matches separately: ".zip" does not find ".zipmod" files) lists the messages that
//     carry such a file; only .zipmod and .zip names are kept. A file that was forwarded or
//     reposted several times in the chat is listed once, under its oldest message.
//  2. The listing's change signature is the file's size and the message date, exactly like the
//     other hosts, so files that were read before are not read again (cache/telegram/<chat>.json).
//  3. For every new file the GUID and version are read with a few small upload.getFile requests
//     (the zip's tail, then only manifest.xml: a few hundred KB at most, never the whole file),
//     by the same readManifest the HTTP hosts use.
//
// Output: data/telegram/<chat>.json (same format as the other hosts) with message links as URLs:
// https://t.me/<name>/<message id>, or https://t.me/c/<id>/<message id> for chats given by id.
// The file is named after the chat's username (or "c_<id>"), not its title, so renaming the
// chat does not throw the cache away.
//
// config/telegram.json is the usual grouped config (see hostedconfig.go) of chat links:
//
//	{ "groups": [ { "name": "manual", "links": ["https://t.me/name", "@name", "https://t.me/c/123"] } ] }
//
// A plain JSON array of links works too. Invite links (t.me/+xxxx) can't be resolved without
// joining: use the t.me/c/<id> link of a chat the account has joined.
//
// Login: use a dedicated Telegram account. Credentials come from the environment (.env):
//
//	TELEGRAM_PHONE        phone number, needed only for the first login
//	TELEGRAM_PASSWORD     2FA password, if the account has one
//	TELEGRAM_CODE         login code, optional: asked on the terminal when missing
//	TELEGRAM_API_ID, TELEGRAM_API_HASH   your own app from my.telegram.org, optional
//	TELEGRAM_PROXY        optional, protocol://user:pass@host:port
//	TELEGRAM_SESSION_DIR  where the session is kept (default telegram_session)
//	TELEGRAM_MIN_INTERVAL minimum time between requests, e.g. 500ms (default 250ms)
//
// The session is saved after the first login. In CI it comes from the TELEGRAM_SESSION secret
// (see .github/workflows/scrape.yml).

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/time/rate"

	"kk-mod-scraper/internal/tgcore"
)

const (
	telegramKind         = "telegram"
	telegramConfig       = "config/telegram.json"
	tgcDefaultSessionDir = "telegram_session"
	tgcDefaultInterval   = 250 * time.Millisecond

	// upload.getFile only accepts offsets and limits that are multiples of 4 KiB, a limit that
	// divides 1 MiB, and a range that stays inside one 1 MiB window. Reading in aligned blocks
	// of 128 KiB satisfies all three.
	tgcBlock = 128 << 10
	// The tail asked for by readManifest is capped to this; the zip's end-of-central-directory
	// record is within the last 64 KiB + 22 bytes.
	tgcTail = 128 << 10
)

// ---------------------------------------------------------------------------
// Chat links
// ---------------------------------------------------------------------------

// parseTgChat turns a chat link into what gotd resolves a chat from (ident: a username or a
// numeric channel id) and a stable, lower-case key.
//
// Accepted: https://t.me/name, t.me/name/123 (the message part is ignored), t.me/s/name, @name,
// https://t.me/c/1234567890 (private chat/channel, the id as in message links), -1001234567890
// or 1234567890.
func parseTgChat(link string) (ident, key string, err error) {
	s := strings.TrimSpace(link)
	if s == "" {
		return "", "", errors.New("empty chat link")
	}
	if strings.HasPrefix(s, "@") {
		name := strings.TrimPrefix(s, "@")
		if name == "" {
			return "", "", fmt.Errorf("invalid chat %q", link)
		}
		return name, strings.ToLower(name), nil
	}
	if n, e := strconv.ParseInt(s, 10, 64); e == nil {
		id := strings.TrimPrefix(strings.TrimPrefix(strconv.FormatInt(n, 10), "-100"), "-")
		if id == "" || id == "0" {
			return "", "", fmt.Errorf("invalid chat id %d", n)
		}
		return id, "c/" + id, nil
	}
	raw := s
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, e := url.Parse(raw)
	if e != nil {
		return "", "", fmt.Errorf("invalid chat link %q: %w", link, e)
	}
	switch strings.ToLower(strings.TrimPrefix(u.Host, "www.")) {
	case "t.me", "telegram.me", "telegram.dog":
	default:
		return "", "", fmt.Errorf("invalid chat link %q: not a t.me link", link)
	}
	var parts []string
	for _, p := range strings.Split(u.Path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "", "", fmt.Errorf("invalid chat link %q: no chat in it", link)
	}
	if parts[0] == "s" && len(parts) > 1 { // t.me/s/name is the web preview of t.me/name
		parts = parts[1:]
	}
	switch {
	case parts[0] == "c":
		if len(parts) < 2 {
			return "", "", fmt.Errorf("invalid chat link %q: no chat id after /c/", link)
		}
		n, e := strconv.ParseInt(parts[1], 10, 64)
		if e != nil || n <= 0 {
			return "", "", fmt.Errorf("invalid chat link %q: %q is not a chat id", link, parts[1])
		}
		id := strconv.FormatInt(n, 10)
		return id, "c/" + id, nil
	case parts[0] == "joinchat" || strings.HasPrefix(parts[0], "+"):
		return "", "", fmt.Errorf("invite link %q cannot be used: put the chat's t.me/c/<id> link or numeric id in the list instead", link)
	}
	return parts[0], strings.ToLower(parts[0]), nil
}

// tgcFolderName is the name of the chat's index and cache files.
func tgcFolderName(key string) string { return strings.ReplaceAll(key, "/", "_") }

// tgcMessageURL is the link to one message of a chat.
func tgcMessageURL(ident, key string, id int) string {
	if strings.HasPrefix(key, "c/") {
		return fmt.Sprintf("https://t.me/c/%s/%d", ident, id)
	}
	return fmt.Sprintf("https://t.me/%s/%d", ident, id)
}

// ---------------------------------------------------------------------------
// Block-aligned random access
// ---------------------------------------------------------------------------

// tgcRanger is a rangeReader over a Telegram file. fetch returns one block (tgcBlock bytes,
// fewer for the last block of the file). Blocks are kept for the life of the ranger, so the
// overlapping reads of readManifest (tail, central directory, header) cost one request each
// block.
type tgcRanger struct {
	size  int64
	fetch func(block int) ([]byte, error)

	mu    sync.Mutex
	cache map[int][]byte
}

func (r *tgcRanger) block(i int) ([]byte, error) {
	r.mu.Lock()
	data, ok := r.cache[i]
	r.mu.Unlock()
	if ok {
		return data, nil
	}
	data, err := r.fetch(i)
	if err != nil {
		return nil, err
	}
	want := min(int64(tgcBlock), r.size-int64(i)*tgcBlock)
	if int64(len(data)) < want {
		return nil, fmt.Errorf("Telegram returned %d bytes for a %d-byte block", len(data), want)
	}
	r.mu.Lock()
	if r.cache == nil {
		r.cache = map[int][]byte{}
	}
	r.cache[i] = data
	r.mu.Unlock()
	return data, nil
}

// Range returns bytes start..end inclusive.
func (r *tgcRanger) Range(start, end int) ([]byte, error) {
	if start < 0 || start > end {
		return nil, fmt.Errorf("invalid range %d-%d", start, end)
	}
	if int64(start) >= r.size {
		return nil, fmt.Errorf("range %d-%d is past the end of the %d-byte file", start, end, r.size)
	}
	if int64(end) >= r.size {
		end = int(r.size) - 1
	}
	out := make([]byte, 0, end-start+1)
	for b := start / tgcBlock; b <= end/tgcBlock; b++ {
		data, err := r.block(b)
		if err != nil {
			return nil, err
		}
		base := b * tgcBlock
		lo := max(start-base, 0)
		hi := min(end-base+1, len(data))
		out = append(out, data[lo:hi]...)
	}
	return out, nil
}

// Suffix returns the last bytes of the file (at most tgcTail), the total size and the offset
// they start at.
func (r *tgcRanger) Suffix(length int) (suffixResult, error) {
	length = min(length, tgcTail, int(r.size))
	start := int(r.size) - length
	data, err := r.Range(start, int(r.size)-1)
	if err != nil {
		return suffixResult{}, err
	}
	return suffixResult{data: data, total: int(r.size), start: start}, nil
}

// ---------------------------------------------------------------------------
// Provider
// ---------------------------------------------------------------------------

// tgcFile is one listed message with a zip. The document's file reference expires after a
// while, so it is replaced (from the message) when Telegram says so.
type tgcFile struct {
	peer  tg.InputPeerClass
	msgID int

	mu  sync.Mutex
	doc *tg.Document
}

func (f *tgcFile) document() *tg.Document {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.doc
}

func (f *tgcFile) setDocument(d *tg.Document) {
	f.mu.Lock()
	f.doc = d
	f.mu.Unlock()
}

type tgcResult struct {
	info manifestInfo
	err  error
}

// tgcProvider is the folderProvider of the Telegram chats. It needs a connected client: see
// RunTelegram, which runs the whole index build inside the client's Run.
type tgcProvider struct {
	ctx     context.Context
	api     *tg.Client
	manager *peers.Manager

	mu    sync.Mutex
	files map[string]*tgcFile // by message URL, filled by Load
	memo  map[int64]tgcResult // by document id: the same file posted in several chats is read once
}

func (p *tgcProvider) Kind() string { return telegramKind }

func (p *tgcProvider) ID(raw string) (string, error) {
	_, key, err := parseTgChat(raw)
	return key, err
}

func (p *tgcProvider) Load(raw string) (*remoteFolder, error) {
	ident, key, err := parseTgChat(raw)
	if err != nil {
		return nil, err
	}
	peer, err := tgcore.GetInputPeer(p.ctx, p.manager, ident)
	if err != nil {
		return nil, fmt.Errorf("cannot open the chat %s: %w", raw, err)
	}
	input := peer.InputPeer()
	msgs, err := p.listDocuments(input, peer.VisibleName())
	if err != nil {
		return nil, fmt.Errorf("cannot read the messages of %s: %w", raw, err)
	}

	// msgs are newest first; a document posted again later is kept under its oldest message.
	oldest := map[int64]*tg.Message{}
	for _, m := range msgs {
		if d, _ := tgcZip(m); d != nil {
			oldest[d.ID] = m
		}
	}

	folder := &remoteFolder{Name: tgcFolderName(key), Listing: map[string]fileSig{}, Labels: map[string]string{}}
	p.mu.Lock()
	if p.files == nil {
		p.files = map[string]*tgcFile{}
	}
	for _, m := range msgs {
		d, name := tgcZip(m)
		if d == nil || oldest[d.ID] != m {
			continue
		}
		u := tgcMessageURL(ident, key, m.ID)
		folder.Listing[u] = fileSig{
			Size:  strconv.FormatInt(d.Size, 10),
			Mtime: time.Unix(int64(m.Date), 0).UTC().Format("2006-01-02 15:04"),
		}
		folder.Labels[u] = name
		p.files[u] = &tgcFile{peer: input, msgID: m.ID, doc: d}
	}
	p.mu.Unlock()
	folder.Probe = p.probe
	return folder, nil
}

// tgcZip returns the document of a message and its file name if it is a .zipmod or .zip.
func tgcZip(m *tg.Message) (*tg.Document, string) {
	media, ok := m.Media.(*tg.MessageMediaDocument)
	if !ok {
		return nil, ""
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok || doc.Size <= 0 {
		return nil, ""
	}
	for _, a := range doc.Attributes {
		if fa, ok := a.(*tg.DocumentAttributeFilename); ok && isZipmodName(fa.FileName) {
			return doc, fa.FileName
		}
	}
	return nil, ""
}

func tgcMessages(res tg.MessagesMessagesClass) []tg.MessageClass {
	switch r := res.(type) {
	case *tg.MessagesMessages:
		return r.Messages
	case *tg.MessagesMessagesSlice:
		return r.Messages
	case *tg.MessagesChannelMessages:
		return r.Messages
	}
	return nil
}

// tgcQueries are the file-name searches run on every chat, one after the other. Telegram
// matches them against the names of files; ".zip" does not match ".zipmod" files, so both are
// needed. tgcZip still checks the extension of every result.
var tgcQueries = []string{".zip", ".zipmod"}

// listDocuments returns the messages of the chat whose file name matches one of tgcQueries,
// newest first, each message once. Only those are asked for (the "documents" filter plus a
// name search), so a big chat full of photos, text and other files costs far fewer requests
// than reading its whole history.
func (p *tgcProvider) listDocuments(peer tg.InputPeerClass, title string) ([]*tg.Message, error) {
	seen := map[int]bool{}
	var out []*tg.Message
	for _, q := range tgcQueries {
		offsetID := 0
		for page := 1; ; page++ {
			res, err := p.api.MessagesSearch(p.ctx, &tg.MessagesSearchRequest{
				Peer:     peer,
				Q:        q,
				Filter:   &tg.InputMessagesFilterDocument{},
				OffsetID: offsetID,
				Limit:    100,
			})
			if err != nil {
				return nil, fmt.Errorf("searching for %q: %w", q, err)
			}
			next := 0
			for _, mc := range tgcMessages(res) {
				m, ok := mc.(*tg.Message)
				if !ok {
					continue
				}
				if next == 0 || m.ID < next {
					next = m.ID
				}
				if !seen[m.ID] {
					seen[m.ID] = true
					out = append(out, m)
				}
			}
			if next == 0 || (offsetID != 0 && next >= offsetID) {
				break // empty page (or no progress): that was the last one
			}
			offsetID = next
			if page%50 == 0 {
				slog.Info("Reading a Telegram chat", "source", telegramKind, "chat", title, "query", q, "files_seen", len(out))
			}
		}
	}
	// The two searches are merged, so put the result back in newest-first order.
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

// probe reads the GUID and version of the zip in one listed message.
func (p *tgcProvider) probe(link string) (manifestInfo, error) {
	p.mu.Lock()
	f := p.files[link]
	p.mu.Unlock()
	if f == nil {
		return manifestInfo{}, errors.New("the message was not listed in this run")
	}
	doc := f.document()
	if m, ok := p.memoGet(doc.ID); ok {
		return m.info, m.err
	}
	r := &tgcRanger{size: doc.Size, fetch: func(block int) ([]byte, error) { return p.fetchBlock(f, block) }}
	info, err := readManifest(r)
	var pe *permanentProbeError
	if err == nil || errors.As(err, &pe) {
		p.memoSet(doc.ID, tgcResult{info, err})
	}
	return info, err
}

func (p *tgcProvider) memoGet(id int64) (tgcResult, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.memo[id]
	return r, ok
}

func (p *tgcProvider) memoSet(id int64, r tgcResult) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.memo == nil {
		p.memo = map[int64]tgcResult{}
	}
	p.memo[id] = r
}

// fetchBlock downloads one aligned block of the file, refreshing the document's file
// reference once if it has expired.
func (p *tgcProvider) fetchBlock(f *tgcFile, block int) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		doc := f.document()
		res, err := p.api.UploadGetFile(p.ctx, &tg.UploadGetFileRequest{
			Location: &tg.InputDocumentFileLocation{
				ID:            doc.ID,
				AccessHash:    doc.AccessHash,
				FileReference: doc.FileReference,
			},
			Offset: int64(block) * tgcBlock,
			Limit:  tgcBlock,
		})
		if err != nil {
			if rpc, ok := tgerr.As(err); ok && strings.HasPrefix(rpc.Type, "FILE_REFERENCE") && attempt == 0 {
				if rerr := p.refresh(f); rerr != nil {
					return nil, rerr
				}
				continue
			}
			return nil, err
		}
		file, ok := res.(*tg.UploadFile)
		if !ok {
			return nil, errors.New("Telegram redirected the download to a CDN, which is not supported")
		}
		return file.Bytes, nil
	}
}

// refresh gets the message again for a new file reference. A message that was deleted since
// it was listed is a permanent error: the file is gone.
func (p *tgcProvider) refresh(f *tgcFile) error {
	ids := []tg.InputMessageClass{&tg.InputMessageID{ID: f.msgID}}
	var (
		res tg.MessagesMessagesClass
		err error
	)
	if ch, ok := f.peer.(*tg.InputPeerChannel); ok {
		res, err = p.api.ChannelsGetMessages(p.ctx, &tg.ChannelsGetMessagesRequest{
			Channel: &tg.InputChannel{ChannelID: ch.ChannelID, AccessHash: ch.AccessHash},
			ID:      ids,
		})
	} else {
		res, err = p.api.MessagesGetMessages(p.ctx, ids)
	}
	if err != nil {
		return fmt.Errorf("refreshing the file reference: %w", err)
	}
	for _, mc := range tgcMessages(res) {
		if m, ok := mc.(*tg.Message); ok && m.ID == f.msgID {
			if d, _ := tgcZip(m); d != nil {
				f.setDocument(d)
				return nil
			}
		}
	}
	return permanent("the message no longer has a file (deleted or edited)")
}

// ---------------------------------------------------------------------------
// Client and login
// ---------------------------------------------------------------------------

// RunTelegram indexes the Telegram chats listed in config/telegram.json and returns how many
// GUIDs are new and how many items failed. args are command-line style flags (nil = defaults),
// the same as the other hosts take. Nothing is done (and no login needed) when the config
// doesn't exist or lists no chats.
func RunTelegram(args []string) (newGuids, failures int) {
	links, err := loadLinkConfig(telegramConfig)
	switch {
	case errors.Is(err, os.ErrNotExist):
		slog.Info("No Telegram chat list; nothing to do", "source", telegramKind, "config", telegramConfig)
		return 0, 0
	case err != nil:
		slog.Error("Config problem", "source", telegramKind, "err", err)
		return 0, 1
	case len(links) == 0:
		slog.Info("No Telegram chats in the config; nothing to do", "source", telegramKind, "config", telegramConfig)
		return 0, 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sessionDir := os.Getenv("TELEGRAM_SESSION_DIR")
	if sessionDir == "" {
		sessionDir = tgcDefaultSessionDir
	}
	p := &tgcProvider{}
	err = tgcRun(ctx, sessionDir, func(ctx context.Context, api *tg.Client, manager *peers.Manager) error {
		p.ctx, p.api, p.manager = ctx, api, manager
		// Telegram is rate limited per account: fewer workers than the HTTP hosts (a later
		// -workers in args still wins).
		newGuids, failures = runHosted(p, append([]string{"-workers", "3"}, args...))
		return nil
	})
	if err != nil {
		slog.Error("Telegram failed", "source", telegramKind, "err", err)
		failures++
	}
	return newGuids, failures
}

// tgcRun opens the session storage, connects (logging in from the environment when the
// session has none yet) and runs f with the connected client.
func tgcRun(ctx context.Context, sessionDir string, f func(context.Context, *tg.Client, *peers.Manager) error) error {
	db, kvd, err := tgcore.Open(sessionDir)
	if err != nil {
		return fmt.Errorf("opening telegram session storage %s: %w", sessionDir, err)
	}
	defer db.Close()
	app, err := tgcApp(ctx, kvd)
	if err != nil {
		return err
	}
	interval := tgcDefaultInterval
	if s := strings.TrimSpace(os.Getenv("TELEGRAM_MIN_INTERVAL")); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < 0 {
			return fmt.Errorf("TELEGRAM_MIN_INTERVAL %q is not a duration like 500ms", s)
		}
		interval = d
	}
	client, err := tgcore.NewClient(ctx, tgcore.Options{
		AppID:            app.AppID,
		AppHash:          app.AppHash,
		Session:          tgcore.NewSession(kvd),
		Middlewares:      []telegram.Middleware{ratelimit.New(rate.Every(interval), 4)},
		Proxy:            os.Getenv("TELEGRAM_PROXY"),
		ReconnectTimeout: 5 * time.Minute,
	})
	if err != nil {
		return fmt.Errorf("creating telegram client: %w", err)
	}
	return client.Run(ctx, func(ctx context.Context) error {
		status, err := client.Auth().Status(ctx)
		if err != nil {
			return err
		}
		if !status.Authorized {
			if err := tgcLogin(ctx, client); err != nil {
				return err
			}
		}
		manager := peers.Options{Storage: tgcore.NewPeers(kvd)}.Build(client.API())
		return f(ctx, client.API(), manager)
	})
}

// tgcApp picks the Telegram app (api id and hash). TELEGRAM_API_ID/TELEGRAM_API_HASH win;
// otherwise the app stored with the session is used, and a new session gets the Telegram
// Desktop app.
func tgcApp(ctx context.Context, kvd tgcore.Storage) (tgcore.App, error) {
	if idStr := os.Getenv("TELEGRAM_API_ID"); idStr != "" {
		id, err := strconv.Atoi(strings.TrimSpace(idStr))
		hash := strings.TrimSpace(os.Getenv("TELEGRAM_API_HASH"))
		if err != nil || hash == "" {
			return tgcore.App{}, errors.New("TELEGRAM_API_ID must be a number and TELEGRAM_API_HASH must be set too")
		}
		return tgcore.App{AppID: id, AppHash: hash}, nil
	}
	if err := tgcore.EnsureApp(ctx, kvd); err != nil {
		return tgcore.App{}, fmt.Errorf("saving telegram app: %w", err)
	}
	return tgcore.GetApp(kvd)
}

// tgcLogin signs in with TELEGRAM_PHONE / TELEGRAM_PASSWORD; the login code is TELEGRAM_CODE
// or typed on the terminal. The session is stored by the client, so this happens once.
func tgcLogin(ctx context.Context, client *telegram.Client) error {
	phone := strings.TrimSpace(os.Getenv("TELEGRAM_PHONE"))
	if phone == "" {
		return errors.New("not logged in to Telegram: set TELEGRAM_PHONE (and TELEGRAM_PASSWORD if the account has 2FA) in .env and run again to enter the login code; in CI, set the TELEGRAM_SESSION secret")
	}
	code := auth.CodeAuthenticatorFunc(func(ctx context.Context, _ *tg.AuthSentCode) (string, error) {
		if c := strings.TrimSpace(os.Getenv("TELEGRAM_CODE")); c != "" {
			return c, nil
		}
		fmt.Fprint(os.Stderr, "Telegram login code: ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", fmt.Errorf("reading the login code: %w (set TELEGRAM_CODE to give it without a terminal)", err)
		}
		return strings.TrimSpace(line), nil
	})
	flow := auth.NewFlow(auth.Constant(phone, os.Getenv("TELEGRAM_PASSWORD"), code), auth.SendCodeOptions{})
	if err := client.Auth().IfNecessary(ctx, flow); err != nil {
		return fmt.Errorf("telegram login: %w", err)
	}
	slog.Info("Logged in to Telegram; the session is saved", "source", telegramKind)
	return nil
}
