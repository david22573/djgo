package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// banEntry implements the `ban` verb. Args are either one queue number
// ("ban 93") or a rewritten "<url>\t<title>" pair from resolveOutsideMu.
func (d *daemon) banEntry(args []string) (string, error) {
	if len(args) == 1 && !strings.HasPrefix(args[0], "http") {
		if n, err := strconv.Atoi(strings.TrimSpace(args[0])); err == nil {
			return d.banIndex(n)
		}
	}
	spec := strings.Join(args, " ")
	url, title, _ := strings.Cut(spec, "\t")
	url = strings.TrimSpace(url)
	title = strings.TrimSpace(title)
	if !strings.HasPrefix(url, "http") {
		return "", errors.New("dj ban needs a track number or a search that resolves")
	}
	if title == "" && d.titles != nil {
		title = d.titles.get(url)
	}
	id := videoIDFromURL(url)
	e, added := d.bans.add(title, id)
	removed := d.purgeBanned()
	d.persistBannedPlaylists() // a queued-track purge rewrites files too, but a
	// ban added while the track is already gone still has stale m3u copies
	verdict := "already banned"
	if added {
		verdict = "banned"
	}
	out := fmt.Sprintf("%s: %s (id %s)", verdict, e.Title, e.ID)
	if removed > 0 {
		out += fmt.Sprintf("\npurged %d from queue", removed)
	}
	return out, nil
}

// banIndex bans the track at 1-based queue number n and drops it.
func (d *daemon) banIndex(n int) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	if n < 1 || n > len(pl) {
		return "", fmt.Errorf("no track #%d", n)
	}
	entry := pl[n-1]
	title := d.titleOf(entry)
	if title == "" {
		title = entry.Title
	}
	if title == "" {
		title = entry.Filename
	}
	e, added := d.bans.add(title, videoIDFromURL(entry.Filename))
	removed := d.purgeBanned()
	d.persistBannedPlaylists()
	verdict := "already banned"
	if added {
		verdict = "banned"
	}
	return fmt.Sprintf("%s: %s\npurged %d from queue", verdict, e.Title, removed), nil
}

// purgeBanned drops every queue entry whose title or id matches a ban. It skips
// the currently playing index when mpv is the only entry left, so a purge never
// leaves mpv with nothing to play while other tracks are wanted.
func (d *daemon) purgeBanned() int {
	if d.bans == nil {
		return 0
	}
	c, err := d.client()
	if err != nil {
		return 0
	}
	pl, err := d.playlist(c)
	if err != nil {
		return 0
	}
	removed := 0
	// walk backwards: playlist-remove shifts every later index
	for i := len(pl) - 1; i >= 0; i-- {
		if d.bans.match(d.titleOf(pl[i]), pl[i].Filename) == nil {
			continue
		}
		ctx, cancel := ctxTimeout(10 * time.Second)
		_, errstr, cerr := c.Call(ctx, "playlist-remove", i)
		cancel()
		if cerr != nil || (errstr != "" && errstr != "success") {
			continue
		}
		removed++
	}
	if removed > 0 {
		d.persistBannedPlaylists()
		go d.snapshotWith(c)
	}
	return removed
}

// persistBannedPlaylists rewrites the on-disk m3u files that a restore would
// otherwise reload with the banned track still inside.
func (d *daemon) persistBannedPlaylists() {
	if d.bans == nil {
		return
	}
	for _, name := range []string{".autosave.m3u", ".restore.m3u"} {
		path := playlistDir() + "/" + name
		tracks, err := loadM3U(path)
		if err != nil || len(tracks) == 0 {
			continue
		}
		keep := make([]Track, 0, len(tracks))
		for _, t := range tracks {
			if d.bans.match(t.Title, t.URL) != nil {
				continue
			}
			keep = append(keep, t)
		}
		if len(keep) == len(tracks) {
			continue
		}
		if len(keep) > 0 {
			_ = writeM3U(path, keep)
		}
	}
	// the json snapshot can list a banned track too
	if snap, err := loadSnapshot(stateFile()); err == nil && len(snap.Tracks) > 0 {
		keep := make([]Track, 0, len(snap.Tracks))
		for _, t := range snap.Tracks {
			if d.bans.match(t.Title, t.URL) != nil {
				continue
			}
			keep = append(keep, t)
		}
		if len(keep) != len(snap.Tracks) && len(keep) > 0 {
			snap.Tracks = keep
			if snap.Pos >= len(keep) {
				snap.Pos = len(keep) - 1
			}
			_ = saveSnapshot(stateFile(), snap)
		}
	}
}

func (d *daemon) unban(spec string) (string, error) {
	if d.bans == nil {
		return "", errors.New("no ban list")
	}
	n, err := strconv.Atoi(strings.TrimSpace(spec))
	if err != nil {
		return "", errors.New("usage: dj unban <n>   (n = number from dj bans)")
	}
	e, ok := d.bans.remove(n)
	if !ok {
		return "", fmt.Errorf("no ban #%d", n)
	}
	return "unbanned: " + e.Title, nil
}

func (d *daemon) bansList() (string, error) {
	if d.bans == nil {
		return "no bans", nil
	}
	list := d.bans.all()
	if len(list) == 0 {
		return "no bans", nil
	}
	var b strings.Builder
	for i, e := range list {
		fmt.Fprintf(&b, "%d. %s", i+1, e.Title)
		if e.ID != "" {
			fmt.Fprintf(&b, "  [%s]", e.ID)
		}
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}
