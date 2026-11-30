package scrapers

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/gotd/td/tg"
)

func TestParseTgChat(t *testing.T) {
	for _, tc := range []struct {
		in, ident, key string
		bad            bool
	}{
		{in: "https://t.me/KK_Share", ident: "KK_Share", key: "kk_share"},
		{in: "t.me/KK_Share/123", ident: "KK_Share", key: "kk_share"},
		{in: "https://t.me/s/KK_Share", ident: "KK_Share", key: "kk_share"},
		{in: "@KK_Share", ident: "KK_Share", key: "kk_share"},
		{in: "https://t.me/c/1234567890", ident: "1234567890", key: "c/1234567890"},
		{in: "https://t.me/c/1234567890/55/77", ident: "1234567890", key: "c/1234567890"},
		{in: "-1001234567890", ident: "1234567890", key: "c/1234567890"},
		{in: "1234567890", ident: "1234567890", key: "c/1234567890"},
		{in: "https://t.me/+AbCdEf", bad: true},
		{in: "https://t.me/joinchat/AbCdEf", bad: true},
		{in: "https://example.com/x", bad: true},
		{in: "", bad: true},
		{in: "https://t.me/c/abc", bad: true},
	} {
		ident, key, err := parseTgChat(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: expected an error, got %q %q", tc.in, ident, key)
			}
			continue
		}
		if err != nil || ident != tc.ident || key != tc.key {
			t.Errorf("%q: got %q %q %v, want %q %q", tc.in, ident, key, err, tc.ident, tc.key)
		}
	}
}

func TestTgcNames(t *testing.T) {
	if got := tgcFolderName("c/123"); got != "c_123" {
		t.Errorf("folder name %q", got)
	}
	if got := tgcMessageURL("KK_Share", "kk_share", 42); got != "https://t.me/KK_Share/42" {
		t.Errorf("public url %q", got)
	}
	if got := tgcMessageURL("123", "c/123", 42); got != "https://t.me/c/123/42" {
		t.Errorf("private url %q", got)
	}
}

// fakeBlocks serves data the way upload.getFile does: aligned blocks, the last one short. It
// records every request.
type fakeBlocks struct {
	data  []byte
	calls []int
}

func (f *fakeBlocks) fetch(block int) ([]byte, error) {
	f.calls = append(f.calls, block)
	lo := block * tgcBlock
	if lo >= len(f.data) {
		return nil, fmt.Errorf("block %d is past the end", block)
	}
	return f.data[lo:min(lo+tgcBlock, len(f.data))], nil
}

func TestTgcRangerRange(t *testing.T) {
	data := make([]byte, 3*tgcBlock+777)
	rand.New(rand.NewSource(1)).Read(data)
	f := &fakeBlocks{data: data}
	r := &tgcRanger{size: int64(len(data)), fetch: f.fetch}

	for _, c := range [][2]int{
		{0, 0}, {0, 99}, {tgcBlock - 5, tgcBlock + 5}, {tgcBlock, 2*tgcBlock - 1},
		{10, 3*tgcBlock + 776}, {len(data) - 1, len(data) - 1}, {len(data) - 10, len(data) + 500}, // end past EOF is clamped
	} {
		got, err := r.Range(c[0], c[1])
		if err != nil {
			t.Fatalf("Range%v: %v", c, err)
		}
		end := min(c[1], len(data)-1)
		if !bytes.Equal(got, data[c[0]:end+1]) {
			t.Errorf("Range%v returned the wrong bytes", c)
		}
	}
	if _, err := r.Range(len(data), len(data)+1); err == nil {
		t.Error("a range starting past the end must fail")
	}
	if _, err := r.Range(5, 4); err == nil {
		t.Error("an inverted range must fail")
	}
	seen := map[int]bool{}
	for _, b := range f.calls {
		if seen[b] {
			t.Errorf("block %d was fetched twice (blocks must be cached)", b)
		}
		seen[b] = true
	}

	s, err := r.Suffix(256 * 1024)
	if err != nil {
		t.Fatal(err)
	}
	if s.total != len(data) || s.start != len(data)-tgcTail || !bytes.Equal(s.data, data[s.start:]) {
		t.Errorf("suffix: total %d start %d len %d", s.total, s.start, len(s.data))
	}

	// A file smaller than the tail.
	small := &fakeBlocks{data: data[:1000]}
	rs := &tgcRanger{size: 1000, fetch: small.fetch}
	s, err = rs.Suffix(256 * 1024)
	if err != nil || s.start != 0 || s.total != 1000 || len(s.data) != 1000 {
		t.Errorf("small suffix: %+v %v", s, err)
	}
}

func TestTgcRangerShortBlock(t *testing.T) {
	r := &tgcRanger{size: 2 * tgcBlock, fetch: func(int) ([]byte, error) { return make([]byte, 10), nil }}
	if _, err := r.Range(0, 5); err == nil {
		t.Error("a block shorter than expected must be an error")
	}
}

// The real thing: readManifest on a zipmod served in aligned blocks, with few requests.
func TestTgcRangerReadsManifest(t *testing.T) {
	for _, bigFirst := range []bool{false, true} {
		zipData := makeZipmod(t, "com.example.tgmod", "1.2.3", bigFirst)
		f := &fakeBlocks{data: zipData}
		info, err := readManifest(&tgcRanger{size: int64(len(zipData)), fetch: f.fetch})
		if err != nil {
			t.Fatalf("bigFirst=%v: %v", bigFirst, err)
		}
		if info.Guid != "com.example.tgmod" || info.Version != "1.2.3" {
			t.Errorf("bigFirst=%v: got %+v", bigFirst, info)
		}
		if limit := (len(zipData)+tgcBlock-1)/tgcBlock + 1; len(f.calls) > limit {
			t.Errorf("bigFirst=%v: %d requests for a %d-byte file", bigFirst, len(f.calls), len(zipData))
		}
	}
}

func TestTgcZip(t *testing.T) {
	doc := func(size int64, names ...string) *tg.MessageMediaDocument {
		d := &tg.Document{ID: 7, Size: size}
		for _, n := range names {
			d.Attributes = append(d.Attributes, &tg.DocumentAttributeFilename{FileName: n})
		}
		return &tg.MessageMediaDocument{Document: d}
	}
	for _, tc := range []struct {
		name  string
		media tg.MessageMediaClass
		want  string
	}{
		{"zipmod", doc(10, "[a] mod.zipmod"), "[a] mod.zipmod"},
		{"zip upper", doc(10, "Mod.ZIP"), "Mod.ZIP"},
		{"rar", doc(10, "mod.rar"), ""},
		{"image", doc(10, "a.png"), ""},
		{"empty file", doc(0, "a.zipmod"), ""},
		{"no name", doc(10), ""},
		{"no media", nil, ""},
		{"photo", &tg.MessageMediaPhoto{}, ""},
		{"empty document", &tg.MessageMediaDocument{Document: &tg.DocumentEmpty{}}, ""},
	} {
		d, name := tgcZip(&tg.Message{ID: 1, Media: tc.media})
		if (d != nil) != (tc.want != "") || name != tc.want {
			t.Errorf("%s: got doc=%v name=%q, want %q", tc.name, d != nil, name, tc.want)
		}
	}
}
