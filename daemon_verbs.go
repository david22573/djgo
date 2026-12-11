package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type daemonState struct {
	OK       bool        `json:"ok"`
	Rev      uint64      `json:"rev"`
	Status   string      `json:"status"`
	Now      daemonNow   `json:"now"`
	Queue    []queueItem `json:"queue"`
	Count    *int        `json:"count"`
	Degraded []string    `json:"degraded,omitempty"`
	QueueOK  bool        `json:"queue_ok"`
}

type daemonNow struct {
	Title    string   `json:"title"`
	TimePos  *float64 `json:"time_pos"`
	Duration *float64 `json:"duration"`
	Paused   *bool    `json:"paused"`
	Volume   *float64 `json:"volume"`
	Pos      *int     `json:"pos"`
	EntryID  *int     `json:"entry_id"`
}

type queueItem struct {
	I       int    `json:"i"`
	EntryID *int   `json:"entry_id"`
	Title   string `json:"title"`
	URL     string `json:"url"`
}

func stateProperty[T any](ctx context.Context, c mpvRawProperties, st *daemonState, name string) *T {
	value, err := readProperty[T](ctx, c, name)
	if err != nil {
		st.Degraded = append(st.Degraded, name)
		return nil
	}
	return &value
}

func stateNumber(ctx context.Context, c mpvRawProperties, st *daemonState, name string) *float64 {
	n := stateProperty[float64](ctx, c, st, name)
	if n != nil && math.Abs(*n) < math.MaxFloat64/100 {
		*n = math.Round(*n*100) / 100
	}
	return n
}

func readProperty[T any](ctx context.Context, c mpvRawProperties, name string) (T, error) {
	var zero T
	raw, err := c.Prop(ctx, name)
	if err != nil {
		return zero, err
	}
	var value *T
	if err := json.Unmarshal(raw, &value); err != nil {
		return zero, err
	}
	if value == nil {
		return zero, errors.New("property unavailable")
	}
	if n, ok := any(*value).(float64); ok && (math.IsNaN(n) || math.IsInf(n, 0)) {
		return zero, errors.New("non-finite property")
	}
	return *value, nil
}

func (d *daemon) state() (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(3 * time.Second)
	defer cancel()
	st := daemonState{OK: true, Rev: d.rev, Queue: []queueItem{}}
	title := stateProperty[string](ctx, c, &st, "media-title")
	st.Now.TimePos = stateNumber(ctx, c, &st, "time-pos")
	st.Now.Duration = stateNumber(ctx, c, &st, "duration")
	st.Now.Paused = stateProperty[bool](ctx, c, &st, "pause")
	st.Now.Volume = stateNumber(ctx, c, &st, "volume")
	st.Now.Pos = stateProperty[int](ctx, c, &st, "playlist-pos")
	count := stateProperty[int](ctx, c, &st, "playlist-count")

	pl, err := readPlaylist(ctx, c)
	if err != nil {
		st.Degraded = append(st.Degraded, "playlist")
	} else {
		st.QueueOK, st.Count = true, count
	}

	pos := st.Now.Pos
	idle := (count != nil && *count == 0) || (pos != nil && *pos < 0)
	loaded := pos != nil && *pos >= 0
	for i, e := range pl {
		label := d.titleOf(e)
		if label == "" || label == e.Filename {
			label = "(loading)"
		}
		id := entryID(e)
		st.Queue = append(st.Queue, queueItem{I: i, Title: label, URL: e.Filename, EntryID: id})
		current := (pos != nil && *pos == i) || (pos == nil && (e.Current || e.Playing))
		if current && !idle {
			loaded = true
			st.Now.EntryID, st.Now.Title = id, label
		}
	}
	if loaded && !idle && st.Now.EntryID == nil && st.QueueOK {
		st.Degraded = append(st.Degraded, "entry_id")
	}
	if idle {
		st.Status = "idle"
	} else {
		if title != nil && *title != "" && *title != "unknown" && !strings.HasPrefix(*title, "watch?v=") {
			st.Now.Title = *title
			loaded = true
		}
		if loaded && st.Now.Paused != nil {
			st.Status = "playing"
			if *st.Now.Paused {
				st.Status = "paused"
			}
		}
	}

	buf, err := json.Marshal(st)
	return string(buf), err
}

type verbReply struct {
	OK      bool   `json:"ok"`
	Rev     uint64 `json:"rev"`
	Out     string `json:"out"`
	EntryID *int   `json:"entry_id,omitempty"`
	Title   string `json:"title,omitempty"`
	Moved   *bool  `json:"moved,omitempty"`
	Pos     *int   `json:"pos,omitempty"`
	AtEnd   bool   `json:"at_end,omitempty"`
	AtStart bool   `json:"at_start,omitempty"`
	File    string `json:"file,omitempty"`
	Path    string `json:"path,omitempty"`
	Count   *int   `json:"count,omitempty"`
}

func (reply verbReply) output(asJSON bool) (string, error) {
	if !asJSON {
		return reply.Out, nil
	}
	reply.OK = true
	b, err := json.Marshal(reply)
	return string(b), err
}

func verbArgs(cmd string, args []string) ([]string, bool) {
	if cmd == "save" && len(args) == 3 && args[1] == "--json" && args[2] == "--overwrite" {
		return []string{args[0], args[2]}, true
	}
	switch cmd {
	case "skip", "prev", "pos", "rm", "append", "shuffle", "restore", "save", "localize":
		if len(args) > 0 && args[len(args)-1] == "--json" {
			return args[:len(args)-1], true
		}
	}
	return args, false
}

func entryID(e playlistEntry) *int {
	if e.ID <= 0 {
		return nil
	}
	return &e.ID
}

func entryIndex(pl []playlistEntry, id int) int {
	for i, e := range pl {
		if e.ID == id {
			return i
		}
	}
	return -1
}

type entryTarget struct {
	number int
	id     int
}

func parseEntryTarget(args []string, usage string) (entryTarget, error) {
	var target entryTarget
	if len(args) == 0 || len(args) > 2 {
		return target, errors.New(usage)
	}
	first := strings.TrimSpace(args[0])
	spec, byID := strings.CutPrefix(first, "id:")
	if !byID {
		n, err := strconv.Atoi(first)
		if err != nil || n < 1 {
			return target, errors.New(usage)
		}
		target.number = n
		if len(args) == 1 {
			return target, nil
		}
		spec, byID = strings.CutPrefix(args[1], "id:")
	} else if len(args) > 1 {
		return target, errors.New(usage)
	}
	id, err := strconv.Atoi(spec)
	if !byID || err != nil || id <= 0 {
		return target, errors.New("invalid entry id")
	}
	target.id = id
	return target, nil
}

func (target entryTarget) index(pl []playlistEntry) (int, error) {
	if target.number == 0 {
		if i := entryIndex(pl, target.id); i >= 0 {
			return i, nil
		}
		return -1, errors.New("entry not found")
	}
	if target.number > len(pl) {
		if target.id != 0 {
			return -1, errors.New("entry id mismatch: playlist index no longer exists")
		}
		return -1, fmt.Errorf("no track #%d", target.number)
	}
	i := target.number - 1
	if target.id != 0 && pl[i].ID != target.id {
		return -1, fmt.Errorf("entry id mismatch at track #%d", target.number)
	}
	return i, nil
}

func isHTTPURL(target string) bool {
	u, err := url.Parse(target)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func checkAudioPath(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("local path must be absolute")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("local path must be a regular non-empty file")
	}
	return nil
}

// appendPlaylistEntry identifies the new entry even when its filename occurs
// elsewhere in the queue.
func appendPlaylistEntry(c restoreMPV, before []playlistEntry, path string) (playlistEntry, int, error) {
	ctx, cancel := ctxTimeout(10 * time.Second)
	err := restoreCall(ctx, c, "loadfile", path, "append")
	cancel()
	if err != nil {
		return playlistEntry{}, -1, fmt.Errorf("append failed: %w", err)
	}

	var added playlistEntry
	idx := -1
	_, err = pollRestore(600*time.Millisecond, func(ctx context.Context) (bool, error) {
		pl, err := readPlaylist(ctx, c)
		if err != nil {
			return false, err
		}
		for i := len(pl) - 1; i >= 0; i-- {
			e := pl[i]
			if e.Filename == path && e.ID > 0 && entryIndex(before, e.ID) < 0 {
				added, idx = e, i
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return playlistEntry{}, -1, fmt.Errorf("verify appended entry: %w", err)
	}
	return added, idx, nil
}

func (d *daemon) appendEntry(args []string, asJSON bool) (string, error) {
	if len(args) < 1 || len(args) > 2 {
		return "", errors.New("usage: dj append <path-or-url> [title]")
	}
	path := args[0]
	remote := isHTTPURL(path)
	if !remote {
		if err := checkAudioPath(path); err != nil {
			return "", err
		}
	}
	title := ""
	if len(args) == 2 {
		title = strings.TrimSpace(args[1])
	}
	if remote && (title == "" || title == "unknown") && d.titles != nil {
		title = d.titles.get(path)
	}
	if d.bans != nil {
		if ban := d.bans.match(title, path); ban != nil {
			return "", errors.New(bannedBrief(*ban))
		}
		if remote && (title == "" || title == "unknown") && d.bans.hasBans() {
			return "", unresolvedBanTitle(path)
		}
	}
	c, err := d.client()
	if err != nil {
		return "", err
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	added, _, err := appendPlaylistEntry(c, pl, path)
	if err != nil {
		return "", err
	}
	if remote && d.titles != nil {
		d.titles.set(path, title)
	}
	if title == "" {
		title = path
	}
	d.rev++
	d.snapshotLater()
	return (verbReply{Rev: d.rev, EntryID: entryID(added), Out: "queued " + title}).output(asJSON)
}

func (d *daemon) shuffle(asJSON bool) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	defer cancel()
	if err := restoreCall(ctx, c, "playlist-shuffle"); err != nil {
		return "", err
	}
	d.rev++
	d.snapshotLater()
	return (verbReply{Rev: d.rev, Out: "shuffled"}).output(asJSON)
}

func (d *daemon) prev(asJSON bool) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	pos, err := jumpPosition(ctx, c)
	if err != nil && len(pl) > 0 {
		return "", err
	}
	moved := false
	reply := verbReply{Rev: d.rev, Pos: &pos, Moved: &moved}
	if pos <= 0 || len(pl) == 0 {
		reply.AtStart, reply.Out = true, "at first track"
		if len(pl) == 0 {
			pos, reply.Out = -1, "queue is empty"
		} else if pos == 0 {
			reply.EntryID = entryID(pl[0])
		}
		return reply.output(asJSON)
	}
	if pos >= len(pl) {
		return "", errors.New("playlist position out of range")
	}
	want := pl[pos-1]
	if err := restoreCall(ctx, c, "set_property", "playlist-pos", pos-1); err != nil {
		return "", err
	}
	pos, err = verifyJump(c, jumpTarget{Idx: pos - 1, File: want.Filename, ID: want.ID}, 600*time.Millisecond)
	if err != nil {
		return "", fmt.Errorf("verify previous track: %w", err)
	}
	d.rev++
	d.snapshotLater()
	moved = true
	reply.Rev, reply.EntryID, reply.Title = d.rev, entryID(want), d.entryLabel(want)
	reply.Out = "previous → " + reply.Title
	return reply.output(asJSON)
}

func (d *daemon) entryLabel(e playlistEntry) string {
	if title := d.titleOf(e); title != "" {
		return title
	}
	return e.Filename
}

func (d *daemon) localize(args []string, asJSON bool) (string, error) {
	if len(args) != 2 {
		return "", errors.New("usage: dj localize <entry_id> <abs-path>")
	}
	id, err := strconv.Atoi(args[0])
	if err != nil || id <= 0 {
		return "", errors.New("invalid entry id")
	}
	c, err := d.client()
	if err != nil {
		return "", err
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	idx := entryIndex(pl, id)
	if idx < 0 {
		return "", errors.New("entry not found")
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	pos, err := jumpPosition(ctx, c)
	cancel()
	if err != nil {
		return "", err
	}
	if idx == pos || pl[idx].Current || pl[idx].Playing {
		return "", errors.New("cannot localize the currently playing track")
	}
	path := args[1]
	if err := checkAudioPath(path); err != nil {
		return "", err
	}
	added, newIdx, err := appendPlaylistEntry(c, pl, path)
	if err != nil {
		return "", err
	}
	if err := replacePlaylistEntry(c, idx, id, newIdx, added.ID); err != nil {
		return "", err
	}
	d.rev++
	d.snapshotLater()
	return (verbReply{Rev: d.rev, EntryID: entryID(added), Out: "localized " + path}).output(asJSON)
}

func replacePlaylistEntry(c restoreMPV, oldIdx, oldID, newIdx, newID int) error {
	rollback := func(cause error) error {
		ctx, cancel := ctxTimeout(5 * time.Second)
		defer cancel()
		pl, err := readPlaylist(ctx, c)
		if err == nil && entryIndex(pl, oldID) < 0 {
			// If the remove succeeded but its reply was lost, keep the replacement.
			return cause
		}
		if err == nil {
			if idx := entryIndex(pl, newID); idx >= 0 {
				err = restoreCall(ctx, c, "playlist-remove", idx)
			}
		}
		if err != nil {
			return errors.Join(cause, fmt.Errorf("rollback localized entry: %w", err))
		}
		return cause
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	defer cancel()
	if err := restoreCall(ctx, c, "playlist-move", newIdx, oldIdx); err != nil {
		return rollback(fmt.Errorf("move localized entry: %w", err))
	}
	pl, err := readPlaylist(ctx, c)
	if err != nil {
		return rollback(err)
	}
	if oldIdx+1 >= len(pl) || pl[oldIdx].ID != newID || pl[oldIdx+1].ID != oldID {
		return rollback(errors.New("playlist entry changed during localization"))
	}
	pos, err := jumpPosition(ctx, c)
	if err != nil {
		return rollback(err)
	}
	if pos == oldIdx+1 || pl[oldIdx+1].Current || pl[oldIdx+1].Playing {
		return rollback(errors.New("cannot localize the currently playing track"))
	}
	if err := restoreCall(ctx, c, "playlist-remove", oldIdx+1); err != nil {
		return rollback(fmt.Errorf("remove original entry: %w", err))
	}
	return nil
}
