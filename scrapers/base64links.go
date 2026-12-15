package scrapers

// Some posts hide their links as base64, once or several times over, e.g.
//
//	YUhSMGNITTZMeTluYjJacGJHVXVhVzh2WkM5RFVsaGhTbWg0ZFE9PQ==
//	  -> aHR0cHM6Ly9nb2ZpbGUuaW8vZC9DUlhhSmh4dQ==
//	  -> https://gofile.io/d/CRXaJhxu
//
// forumKind.postLinksIn (forum.go) also looks into such tokens. It is used for the posts of
// the forum only (forum search and forum threads); the Bepis, pixiv and Telegram collectors
// do not decode base64.
// A token only counts when it decodes to printable text; the decoded text is searched for
// links like any other text, and decoded again if it holds more tokens.

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	base64MaxDepth  = 3   // layers of encoding that are undone
	base64MaxTokens = 200 // tokens tried per text, so a huge post can't cost much
)

// at least 16 characters: 12 bytes, the size of the shortest useful link
var base64TokenRe = regexp.MustCompile(`[A-Za-z0-9+/_-]{16,}={0,2}`)

// decodeBase64Token decodes a token of the standard or the URL-safe alphabet, with or without
// padding. ok is false if it is no base64 or does not decode to printable text.
func decodeBase64Token(tok string) (string, bool) {
	tok = strings.TrimRight(tok, "=")
	if len(tok)%4 == 1 {
		return "", false
	}
	var raw []byte
	var err error
	if strings.ContainsAny(tok, "-_") {
		raw, err = base64.RawURLEncoding.DecodeString(tok)
	} else {
		raw, err = base64.RawStdEncoding.DecodeString(tok)
	}
	if err != nil || !utf8.Valid(raw) {
		return "", false
	}
	for _, r := range string(raw) {
		if !unicode.IsPrint(r) && !unicode.IsSpace(r) {
			return "", false
		}
	}
	return string(raw), true
}

// base64Decoded returns the texts hidden in the base64 tokens of s, with the texts hidden in
// those again (up to base64MaxDepth layers).
func base64Decoded(s string) []string {
	var out []string
	var walk func(text string, depth int)
	tried := 0
	walk = func(text string, depth int) {
		if depth == 0 {
			return
		}
		for _, tok := range base64TokenRe.FindAllString(text, -1) {
			if tried >= base64MaxTokens {
				return
			}
			tried++
			if dec, ok := decodeBase64Token(tok); ok {
				out = append(out, dec)
				walk(dec, depth-1)
			}
		}
	}
	walk(s, base64MaxDepth)
	return out
}
