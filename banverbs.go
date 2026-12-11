package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return d.applyBan(title, videoIDFromURL(url))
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
	return d.applyBan(title, videoIDFromURL(entry.Filename))
}

func (d *daemon) applyBan(title, id string) (string, error) {
	if d.bans == nil {
		return "", errors.New("no ban list")
	}
	e, added, persistErr := d.bans.add(title, id)
	if errors.Is(persistErr, errNothingToBan) {
		return "", persistErr
	}
	removed, playingRemoved, purgeErr := d.purgeBannedQueue()
	if added && removed == 0 {
		d.rev++
	}
	filesErr := d.persistBannedPlaylists()
	summary := fmt.Sprintf("purged %d from queue", removed)
	if playingRemoved {
		summary += "\ncurrently playing track was removed"
	}
	if purgeErr != nil {
		purgeErr = fmt.Errorf("purge queue: %w", purgeErr)
	}
	label := e.Title
	if e.ID != "" {
		label = strings.TrimSpace(fmt.Sprintf("%s (id %s)", label, e.ID))
	}
	if persistErr != nil {
		err := fmt.Errorf("banned but NOT persisted (%w) — will be lost on restart: %s", persistErr, label)
		return summary, errors.Join(err, purgeErr, filesErr)
	}
	verdict := "already banned"
	if added {
		verdict = "banned"
	}
	return fmt.Sprintf("%s: %s\n%s", verdict, label, summary), errors.Join(purgeErr, filesErr)
}

// purgeBanned removes banned queue entries and verifies the remapped position
// when the playing track survives. mpv advances if that track is removed.
func (d *daemon) purgeBanned() (int, error) {
	removed, _, err := d.purgeBannedQueue()
	return removed, err
}

func (d *daemon) purgeBannedQueue() (removed int, playingRemoved bool, err error) {
	if d.bans == nil {
		return 0, false, nil
	}
	c, err := d.client()
	if err != nil {
		if _, statErr := os.Lstat(d.sock); errors.Is(statErr, os.ErrNotExist) {
			// An offline ban still applies to saved playlists and future adds.
			return 0, false, nil
		}
		return 0, false, err
	}
	pl, err := d.playlist(c)
	if err != nil || len(pl) == 0 {
		return 0, false, err
	}
	pos, err := snapshotProperty[int](c, "playlist-pos", 3*time.Second)
	if err != nil {
		return 0, false, err
	}
	newPos := pos
	// walk backwards: playlist-remove shifts every later index
	for i := len(pl) - 1; i >= 0; i-- {
		if d.bans.match(d.titleOf(pl[i]), pl[i].Filename) == nil {
			continue
		}
		ctx, cancel := ctxTimeout(10 * time.Second)
		_, errstr, cerr := c.Call(ctx, "playlist-remove", i)
		cancel()
		if cerr != nil {
			// A timed-out removal may still have changed mpv's indexes.
			return removed, playingRemoved, fmt.Errorf("remove track #%d: %w", i+1, cerr)
		}
		if errstr != "" && errstr != "success" {
			err = fmt.Errorf("remove track #%d: %s", i+1, errstr)
			break
		}
		if removed == 0 {
			d.rev++
		}
		removed++
		if i == pos {
			playingRemoved = true
		}
		if i < pos {
			newPos--
		}
	}
	if removed > 0 && !playingRemoved && pos >= 0 && pos < len(pl) {
		want := jumpTarget{Idx: newPos, File: pl[pos].Filename, ID: pl[pos].ID}
		ctx, cancel := ctxTimeout(10 * time.Second)
		_, errstr, jumpErr := c.Call(ctx, "set_property", "playlist-pos", want.Idx)
		cancel()
		if jumpErr == nil && errstr != "" && errstr != "success" {
			jumpErr = errors.New(errstr)
		}
		if jumpErr == nil {
			_, jumpErr = verifyJump(c, want, 600*time.Millisecond)
		}
		if jumpErr != nil {
			err = errors.Join(err, fmt.Errorf("restore playing track at #%d: %w", want.Idx+1, jumpErr))
		}
	}
	if err == nil && removed > 0 && removed < len(pl) {
		d.snapshotLater()
	}
	return removed, playingRemoved, err
}

// persistBannedPlaylists rewrites the on-disk m3u files that a restore would
// otherwise reload with the banned track still inside.
func (d *daemon) persistBannedPlaylists() error {
	if d.bans == nil {
		return nil
	}
	d.snapMu.Lock()
	defer d.snapMu.Unlock()
	banned := func(t Track) bool { return d.bans.match(t.Title, t.URL) != nil }
	var result error
	recordError := func(path string, err error) {
		if err != nil {
			result = errors.Join(result, fmt.Errorf("purge saved tracks in %s: %w", path, err))
		}
	}
	for _, name := range []string{".autosave.m3u", ".restore.m3u"} {
		path := filepath.Join(playlistDir(), name)
		tracks, err := loadM3U(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				recordError(path, err)
			}
			continue
		}
		keep, _ := filterBannedTracks(tracks, 0, banned)
		if len(keep) == len(tracks) {
			continue
		}
		if len(keep) == 0 {
			fmt.Fprintf(os.Stderr, "ban purge: keeping %s because all tracks match\n", path)
			continue
		}
		recordError(path, writeM3U(path, keep))
	}
	path := stateFile()
	snap, err := loadSnapshot(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			recordError(path, err)
		}
		return result
	}
	keep, pos := filterBannedTracks(snap.Tracks, snap.Pos, banned)
	if len(keep) == len(snap.Tracks) {
		return result
	}
	if len(keep) == 0 {
		fmt.Fprintf(os.Stderr, "ban purge: keeping %s because all tracks match\n", path)
		return result
	}
	if snap.Pos < 0 || snap.Pos >= len(snap.Tracks) || banned(snap.Tracks[snap.Pos]) {
		snap.TimePos = 0 // The saved offset belonged to a different track.
	}
	snap.Tracks, snap.Pos = keep, pos
	if err := saveSnapshot(path, snap); err != nil {
		recordError(path, err)
	} else {
		d.lastGood = &snap
		// Supersede any in-flight autosave read from before the purge.
		d.lastSnapAt, d.lastSnapErr = time.Now(), nil
	}
	return result
}

func (d *daemon) unban(spec string) (string, error) {
	if d.bans == nil {
		return "", errors.New("no ban list")
	}
	n, err := strconv.Atoi(strings.TrimSpace(spec))
	if err != nil {
		return "", errors.New("usage: dj unban <n>   (n = number from dj bans)")
	}
	e, ok, err := d.bans.remove(n)
	if !ok {
		return "", fmt.Errorf("no ban #%d", n)
	}
	d.rev++
	if err != nil {
		return "", fmt.Errorf("unbanned but NOT persisted (%w) — will be lost on restart: %s", err, e.Title)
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
