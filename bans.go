package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Ban is one refused artist/track. Pattern is a normalized lowercase substring
// matched against a candidate's title; ID pins one exact upload when known.
type Ban struct {
	Pattern string    `json:"pattern"`
	Title   string    `json:"title"`
	ID      string    `json:"id,omitempty"`
	At      time.Time `json:"at"`
}

// banList is the persistent "never queue this again" set. Stored at
// ~/.dj/bans.json so a daemon restart (and `restore`) keeps honoring it.
type banList struct {
	mu    sync.Mutex
	m     []Ban
	path  string
	dirty bool
}

var (
	errNothingToBan = errors.New("nothing to ban: no title and no video id")
	reBracket       = regexp.MustCompile(`[\(\[\{][^\)\]\}]*[\)\]\}]`)
	reOfficial      = regexp.MustCompile(`(?i)\b(official|lyrics?|audio|video|visualizer|hd|4k|explicit)\b`)
	reSpaces        = regexp.MustCompile(`\s+`)
)

// normalizeTitle reduces an upload title to what a person would name the song:
// bracket groups, "official audio"-style words, and punctuation noise dropped.
func normalizeTitle(s string) string {
	s = reBracket.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "|", " ")
	s = reOfficial.ReplaceAllString(s, " ")
	s = strings.ToLower(s)
	s = reSpaces.ReplaceAllString(s, " ")
	return strings.TrimSpace(strings.TrimSuffix(s, " -"))
}

func newBanList(path string) *banList {
	b := &banList{path: path}
	if buf, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(buf, &b.m)
	}
	return b
}

// load re-reads the file so a hand-edited bans.json is picked up without a
// daemon restart.
func (b *banList) load() {
	if buf, err := os.ReadFile(b.path); err == nil {
		var m []Ban
		if json.Unmarshal(buf, &m) == nil {
			b.m = m
		}
	}
}

func (b *banList) persist() (err error) {
	defer func() { b.dirty = err != nil }()
	buf, err := json.MarshalIndent(b.m, "", " ")
	if err != nil {
		return err
	}
	if previous, err := os.ReadFile(b.path); err == nil {
		if err := writeAtomic(b.path+".bak", ".bans-backup-*.tmp", func(f *os.File) error {
			_, err := f.Write(previous)
			return err
		}); err != nil {
			fmt.Fprintf(os.Stderr, "backup ban list: %v\n", err)
		}
	}
	return writeAtomic(b.path, ".bans-*.tmp", func(f *os.File) error {
		_, err := f.Write(buf)
		return err
	})
}

func (b *banList) all() []Ban {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Ban, len(b.m))
	copy(out, b.m)
	return out
}

func (b *banList) hasBans() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.m) > 0
}

func banPattern(title string) string {
	pattern := normalizeTitle(title)
	if pattern == "" {
		pattern = strings.ToLower(strings.TrimSpace(title))
	}
	return pattern
}

// match returns the ban that covers this title/url pair, or nil.
func (b *banList) match(title, url string) *Ban {
	id := videoIDFromURL(url)
	norm := banPattern(title)
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.m {
		e := b.m[i]
		if e.ID != "" && id != "" && e.ID == id {
			return &e
		}
		if e.Pattern == "" || norm == "" {
			continue
		}
		if strings.Contains(norm, e.Pattern) || strings.Contains(e.Pattern, norm) && len(norm) >= 3 {
			return &e
		}
	}
	return nil
}

// add inserts a ban and reports whether it was new and whether it was saved.
func (b *banList) add(title, id string) (Ban, bool, error) {
	pattern := banPattern(title)
	if pattern == "" && id == "" {
		return Ban{}, false, errNothingToBan
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, e := range b.m {
		if e.Pattern == pattern && (id == "" || e.ID == id) {
			if b.dirty {
				return e, false, b.persist()
			}
			return e, false, nil
		}
	}
	e := Ban{Pattern: pattern, Title: title, ID: id, At: time.Now()}
	b.m = append(b.m, e)
	return e, true, b.persist()
}

// remove drops the ban at 1-based index n.
func (b *banList) remove(n int) (Ban, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n < 1 || n > len(b.m) {
		return Ban{}, false, nil
	}
	e := b.m[n-1]
	b.m = append(b.m[:n-1], b.m[n:]...)
	return e, true, b.persist()
}

// videoIDFromURL pulls a YouTube id out of a url; empty when it is not one.
func videoIDFromURL(url string) string {
	for _, sep := range []string{"watch?v=", "youtu.be/", "/shorts/", "/embed/"} {
		if i := strings.Index(url, sep); i >= 0 {
			rest := url[i+len(sep):]
			for j, r := range rest {
				if r == '&' || r == '?' || r == '/' {
					rest = rest[:j]
					break
				}
			}
			if validVideoID(rest) {
				return rest
			}
		}
	}
	return ""
}

// bannedBrief is the one-line reason shown when an add is refused.
func bannedBrief(e Ban) string {
	t := e.Title
	if t == "" {
		t = e.Pattern
	}
	if t == "" {
		t = e.ID
	}
	return "banned: " + t
}
