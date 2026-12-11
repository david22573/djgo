package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type verbTestPlayer struct {
	mu        sync.Mutex
	entries   []playlistEntry
	props     map[string]any
	pos       int
	nextID    int
	fail      string
	checkLock func()
	writes    int
}

func newVerbTestDaemon(t *testing.T, entries ...playlistEntry) (*daemon, *verbTestPlayer) {
	t.Helper()
	rigEnv(t)
	liveGuard(t)
	player := &verbTestPlayer{
		entries: append([]playlistEntry{}, entries...),
		props:   map[string]any{"pause": false, "time-pos": 12.34, "duration": 180.5, "volume": 100.0},
		nextID:  100,
	}
	if len(entries) == 0 {
		player.pos = -1
	}
	conn, peer := net.Pipe()
	c := &ipcClient{conn: conn, closed: make(chan struct{}), pending: make(map[uint64]chan ipcReply)}
	d := &daemon{
		sock: mpvSock(), ctl: ctlSock(), ipc: c,
		titles: newTitleCache(filepath.Join(filepath.Dir(mpvSock()), "titles.json")),
		bans:   newBanList(filepath.Join(filepath.Dir(mpvSock()), "bans.json")),
	}
	d.titles.resolveFn = func(string) string {
		t.Error("unexpected title lookup")
		return ""
	}
	done := make(chan struct{})
	go c.readLoop()
	go func() {
		defer close(done)
		defer peer.Close()
		dec, enc := json.NewDecoder(peer), json.NewEncoder(peer)
		for {
			var req struct {
				Command   []any  `json:"command"`
				RequestID uint64 `json:"request_id"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			data, status := player.call(req.Command)
			if err := enc.Encode(map[string]any{"request_id": req.RequestID, "data": data, "error": status}); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		d.mu.Lock()
		d.disconnectMPV()
		d.mu.Unlock()
		<-done
	})
	return d, player
}

func (p *verbTestPlayer) call(cmd []any) (any, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cmd[0] == "get_property" {
		name := cmd[1].(string)
		if value, ok := p.props[name]; ok {
			if value == "unavailable" {
				return nil, "property unavailable"
			}
			return value, "success"
		}
		switch name {
		case "playlist":
			return slices.Clone(p.entries), "success"
		case "playlist-count":
			return len(p.entries), "success"
		case "playlist-pos":
			return p.pos, "success"
		case "media-title":
			if p.pos >= 0 && p.pos < len(p.entries) {
				return p.entries[p.pos].Title, "success"
			}
			return nil, "property unavailable"
		default:
			return nil, "unexpected property"
		}
	}
	p.writes++
	if p.checkLock != nil {
		p.checkLock()
	}
	if cmd[0] == p.fail {
		p.fail = ""
		return nil, "injected command error"
	}

	number := func(i int) int { return int(cmd[i].(float64)) }
	current := 0
	if p.pos >= 0 && p.pos < len(p.entries) {
		current = p.entries[p.pos].ID
	}
	switch cmd[0] {
	case "set_property":
		if cmd[1] == "playlist-pos" {
			p.pos = number(2)
		} else {
			p.props[cmd[1].(string)] = cmd[2]
		}
	case "loadfile":
		if cmd[2] != "append" {
			return nil, "expected append"
		}
		p.nextID++
		p.entries = append(p.entries, playlistEntry{ID: p.nextID, Filename: cmd[1].(string)})
	case "loadlist":
		if cmd[2] != "replace" {
			return nil, "expected replace"
		}
		tracks, err := loadM3U(cmd[1].(string))
		if err != nil {
			return nil, err.Error()
		}
		p.entries = make([]playlistEntry, 0, len(tracks))
		for _, tr := range tracks {
			p.nextID++
			p.entries = append(p.entries, playlistEntry{ID: p.nextID, Filename: tr.URL, Title: tr.Title})
		}
		p.pos = 0
	case "playlist-move":
		from, to := number(1), number(2)
		e := p.entries[from]
		p.entries = slices.Delete(p.entries, from, from+1)
		p.entries = slices.Insert(p.entries, to, e)
		p.pos = entryIndex(p.entries, current)
	case "playlist-remove":
		i := number(1)
		p.entries = slices.Delete(p.entries, i, i+1)
		p.pos = entryIndex(p.entries, current)
	case "playlist-shuffle":
		slices.Reverse(p.entries)
		p.pos = entryIndex(p.entries, current)
	case "playlist-next":
		if p.pos+1 >= len(p.entries) {
			return nil, "end of queue"
		}
		p.pos++
	default:
		return nil, "unexpected command"
	}
	return nil, "success"
}

func testDaemonVerb(d *daemon, cmd string, args ...string) ctlReply {
	req, early := d.resolveOutsideMu(ctlRequest{ID: 12, Cmd: cmd, Args: args})
	if early != nil {
		return *early
	}
	d.mu.Lock()
	rep, after := d.handle(req)
	d.mu.Unlock()
	if after != nil {
		rep = after(rep)
	}
	return rep
}

func verbOK(t *testing.T, d *daemon, cmd string, args ...string) string {
	t.Helper()
	rep := testDaemonVerb(d, cmd, args...)
	if rep.Err != "" || rep.ID != 12 {
		t.Fatalf("%s %q = %+v", cmd, args, rep)
	}
	return rep.Out
}

func verbError(t *testing.T, d *daemon, want, cmd string, args ...string) {
	t.Helper()
	if rep := testDaemonVerb(d, cmd, args...); !strings.Contains(rep.Err, want) {
		t.Fatalf("%s %q = %+v, want error containing %q", cmd, args, rep, want)
	}
}

func decodeVerbJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var result T
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return result
}

func stateOf(t *testing.T, d *daemon) daemonState {
	t.Helper()
	return decodeVerbJSON[daemonState](t, verbOK(t, d, "state"))
}

func jsonVerb(t *testing.T, d *daemon, cmd string, args ...string) verbReply {
	t.Helper()
	reply := decodeVerbJSON[verbReply](t, verbOK(t, d, cmd, append(args, "--json")...))
	if !reply.OK || reply.Out == "" {
		t.Fatalf("%s reply = %+v", cmd, reply)
	}
	return reply
}

func pointerIs[T comparable](value *T, want T) bool {
	return value != nil && *value == want
}

func testEntry(id int, title string) playlistEntry {
	return playlistEntry{ID: id, Filename: "https://example.test/" + title, Title: title}
}

func TestStateVerbJSONAndNullables(t *testing.T) {
	d, mpv := newVerbTestDaemon(t, testEntry(123, "track"))
	s := stateOf(t, d)
	if !s.OK || s.Rev != 0 || !s.QueueOK || s.Status != "playing" || len(s.Degraded) != 0 ||
		s.Now.Title != "track" || !pointerIs(s.Now.Paused, false) || !pointerIs(s.Now.Pos, 0) ||
		!pointerIs(s.Now.TimePos, 12.34) || !pointerIs(s.Now.Duration, 180.5) || !pointerIs(s.Now.Volume, 100.0) ||
		!pointerIs(s.Count, 1) || !pointerIs(s.Now.EntryID, 123) ||
		len(s.Queue) != 1 || s.Queue[0].I != 0 || !pointerIs(s.Queue[0].EntryID, 123) ||
		s.Queue[0].Title != "track" || s.Queue[0].URL != "https://example.test/track" {
		t.Fatalf("playing state = %+v", s)
	}
	mpv.mu.Lock()
	mpv.props["pause"] = true
	mpv.mu.Unlock()
	if s := stateOf(t, d); s.Status != "paused" || !pointerIs(s.Now.Paused, true) {
		t.Fatalf("paused state = %+v", s)
	}
	mpv.mu.Lock()
	mpv.pos = -1
	mpv.mu.Unlock()
	if s := stateOf(t, d); s.Status != "idle" || !pointerIs(s.Now.Pos, -1) ||
		!pointerIs(s.Count, 1) || s.Now.EntryID != nil || len(s.Queue) != 1 {
		t.Fatalf("idle with queued track = %+v", s)
	}
	mpv.mu.Lock()
	mpv.entries = []playlistEntry{}
	mpv.props["playlist-pos"] = nil
	mpv.mu.Unlock()
	if s := stateOf(t, d); s.Status != "idle" || s.Now.Pos != nil || !pointerIs(s.Count, 0) ||
		len(s.Queue) != 0 || s.Queue == nil {
		t.Fatalf("empty idle state = %+v", s)
	}

	mpv.mu.Lock()
	mpv.props = map[string]any{
		"media-title": "unavailable", "pause": nil, "playlist-pos": "unavailable",
		"playlist-count": 1, "playlist": nil, "time-pos": nil,
		"duration": json.RawMessage("1e999"), "volume": "NaN",
	}
	mpv.mu.Unlock()
	s = stateOf(t, d)
	want := []string{"media-title", "time-pos", "duration", "pause", "volume", "playlist-pos", "playlist"}
	if s.Status != "" || s.Now.TimePos != nil || s.Now.Duration != nil || s.Now.Volume != nil ||
		s.Now.Paused != nil || s.Now.Pos != nil || s.Now.EntryID != nil ||
		s.Count != nil || s.QueueOK || len(s.Queue) != 0 || s.Queue == nil || !slices.Equal(s.Degraded, want) {
		t.Fatalf("degraded state = %+v, want degraded %v", s, want)
	}
	mpv.mu.Lock()
	mpv.props = map[string]any{"playlist-count": "unavailable", "pause": true}
	mpv.entries = []playlistEntry{{Filename: "/audio.wav"}}
	mpv.pos = 0
	writes := mpv.writes
	mpv.mu.Unlock()
	if s := stateOf(t, d); s.Count != nil || !s.QueueOK || s.Status != "paused" ||
		s.Now.EntryID != nil || len(s.Queue) != 1 || s.Queue[0].EntryID != nil ||
		!slices.Contains(s.Degraded, "playlist-count") || !slices.Contains(s.Degraded, "entry_id") {
		t.Fatalf("partially available state = %+v", s)
	}
	if writes != 0 {
		t.Fatalf("state issued %d mpv writes", writes)
	}
	verbError(t, &daemon{sock: mpvSock()}, "mpv not running", "state")
}

func TestRevIncrementsOnMutations(t *testing.T) {
	first, banned := testEntry(10, "first"), testEntry(20, "ban this")
	d, _ := newVerbTestDaemon(t, first, banned)
	const addURL = "https://example.test/add"
	d.titles.set(addURL, "Added")
	local := restoreAudio(t, 1)[0].URL
	tests := []struct {
		cmd  string
		args []string
		out  string
	}{
		{"pause", nil, "paused"},
		{"play", nil, "playing"},
		{"vol", []string{"45"}, "volume: 45"},
		{"add", []string{addURL}, "queued: Added"},
		{"append", []string{local}, "queued " + local},
		{"pos", []string{"2"}, "jumped to #2: ban this"},
		{"skip", nil, "skipped → Added"},
		{"prev", nil, "previous → ban this"},
		{"rm", []string{"1"}, "removed #1: first"},
		{"shuffle", nil, "shuffled"},
		{"ban", []string{"3"}, "purged 1 from queue"},
	}
	for i, tt := range tests {
		if out := verbOK(t, d, tt.cmd, tt.args...); !strings.Contains(out, tt.out) {
			t.Fatalf("%s = %q, want %q", tt.cmd, out, tt.out)
		}
		if s := stateOf(t, d); s.Rev != uint64(i+1) {
			t.Fatalf("state after %s has rev %d, want %d", tt.cmd, s.Rev, i+1)
		}
	}
	rev := stateOf(t, d).Rev
	if got := verbOK(t, d, "vol"); got != "volume: 45" {
		t.Fatalf("volume query = %q", got)
	}
	verbError(t, d, "usage:", "vol", "NaN")
	verbError(t, d, "entry not found", "rm", "id:9999")
	if reply := jsonVerb(t, d, "save"); reply.Rev != rev || !strings.HasPrefix(reply.File, "dj-") {
		t.Fatalf("autosave reply = %+v, want rev %d and default filename", reply, rev)
	}
	if s := stateOf(t, d); s.Rev != rev {
		t.Fatalf("read-only and rejected requests changed rev from %d to %d", rev, s.Rev)
	}
}

func TestAppendLocalPathAndBanGate(t *testing.T) {
	d, _ := newVerbTestDaemon(t)
	addTestBan(t, d.bans, "blocked song", "")
	local := restoreAudio(t, 1)[0].URL
	reply := jsonVerb(t, d, "append", local, "Local title")
	if reply.Rev != 1 || reply.EntryID == nil || reply.Out != "queued Local title" {
		t.Fatalf("append reply = %+v", reply)
	}
	verbError(t, d, "absolute", "append", "relative.wav")
	verbError(t, d, "non-empty file", "append", filepath.Dir(local))
	empty := filepath.Join(filepath.Dir(local), "empty.wav")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	verbError(t, d, "non-empty file", "append", empty)
	verbError(t, d, "banned", "append", local, "Blocked song")
	verbError(t, d, "banned", "append", "https://example.test/unresolved", "Blocked song")
	d.titles.resolveFn = func(url string) string {
		switch url {
		case "https://example.test/blocked":
			return "Blocked song"
		case "https://example.test/allowed":
			return "Safe song"
		case "https://example.test/unresolved":
			return ""
		default:
			t.Errorf("unexpected title lookup for %s", url)
			return ""
		}
	}
	verbError(t, d, "banned", "append", "https://example.test/blocked")
	verbError(t, d, "can't verify ban list", "append", "https://example.test/unresolved")
	if out := verbOK(t, d, "append", "https://example.test/allowed"); out != "queued Safe song" {
		t.Fatalf("append allowed URL = %q", out)
	}
	const titled = "http://example.test/titled"
	if out := verbOK(t, d, "append", titled, "Provided title"); out != "queued Provided title" ||
		d.titles.get(titled) != "Provided title" {
		t.Fatalf("append titled URL = %q, cache = %q", out, d.titles.get(titled))
	}
	if s := stateOf(t, d); s.Rev != 3 || len(s.Queue) != 3 || s.Queue[2].Title != "Provided title" {
		t.Fatalf("state after append = %+v", s)
	}
}

func TestShufflePrevAndEntryIDRmPos(t *testing.T) {
	d, _ := newVerbTestDaemon(t, testEntry(10, "one"), testEntry(20, "two"), testEntry(30, "three"))
	if r := jsonVerb(t, d, "prev"); r.Rev != 0 || !r.AtStart || !pointerIs(r.Moved, false) || !pointerIs(r.Pos, 0) {
		t.Fatalf("prev boundary = %+v", r)
	}
	if r := jsonVerb(t, d, "shuffle"); r.Rev != 1 || r.Out != "shuffled" {
		t.Fatalf("shuffle = %+v", r)
	}
	verbError(t, d, "mismatch", "pos", "1", "id:20", "--json")
	verbError(t, d, "mismatch", "rm", "1", "id:20", "--json")
	verbError(t, d, "entry not found", "pos", "id:999", "--json")
	if r := jsonVerb(t, d, "skip"); r.Rev != 1 || !r.AtEnd || !pointerIs(r.Moved, false) {
		t.Fatalf("skip boundary = %+v", r)
	}
	if r := jsonVerb(t, d, "prev"); r.Rev != 2 || !pointerIs(r.Moved, true) ||
		!pointerIs(r.Pos, 1) || !pointerIs(r.EntryID, 20) {
		t.Fatalf("prev movement = %+v", r)
	}
	if r := jsonVerb(t, d, "pos", "id:30"); r.Rev != 3 || !pointerIs(r.Pos, 0) ||
		!pointerIs(r.EntryID, 30) || r.Out != "jumped to #1: three" {
		t.Fatalf("pos by ID = %+v", r)
	}
	verbError(t, d, "currently playing", "rm", "id:30")
	if r := jsonVerb(t, d, "skip"); r.Rev != 4 || !pointerIs(r.Moved, true) ||
		!pointerIs(r.Pos, 1) || !pointerIs(r.EntryID, 20) {
		t.Fatalf("next movement = %+v", r)
	}
	if r := jsonVerb(t, d, "pos", "2", "id:20"); r.Rev != 5 || !pointerIs(r.Pos, 1) {
		t.Fatalf("pos with expected ID = %+v", r)
	}
	if r := jsonVerb(t, d, "rm", "id:30"); r.Rev != 6 || !pointerIs(r.EntryID, 30) {
		t.Fatalf("rm by ID = %+v", r)
	}
	if r := jsonVerb(t, d, "rm", "2", "id:10"); r.Rev != 7 || !pointerIs(r.EntryID, 10) {
		t.Fatalf("rm with expected ID = %+v", r)
	}
	if s := stateOf(t, d); len(s.Queue) != 1 || !pointerIs(s.Now.EntryID, 20) {
		t.Fatalf("state after removing tracks = %+v", s)
	}
}

func TestSaveOverwriteProtectionAndRestorePath(t *testing.T) {
	d, _ := newVerbTestDaemon(t, testEntry(10, "original"), testEntry(20, "blocked song"))
	// Restore probes for a running mpv before using the attached fake IPC.
	ln, err := net.Listen("unix", d.sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	dir := t.TempDir()
	saved := filepath.Join(dir, "mix.m3u")
	if err := os.WriteFile(saved, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}
	verbError(t, d, "playlist exists: mix.m3u", "save", saved, "--json")
	if data, err := os.ReadFile(saved); err != nil || string(data) != "keep me" {
		t.Fatalf("existing playlist = %q, %v", data, err)
	}
	dangling := filepath.Join(dir, "dangling.m3u")
	missing := filepath.Join(dir, "missing.m3u")
	if err := os.Symlink(missing, dangling); err != nil {
		t.Fatal(err)
	}
	verbError(t, d, "playlist exists: dangling.m3u", "save", dangling)
	if target, err := os.Readlink(dangling); err != nil || target != missing {
		t.Fatalf("save changed the dangling symlink: %q, %v", target, err)
	}
	if r := jsonVerb(t, d, "save", saved, "--overwrite"); r.Rev != 0 ||
		r.Path != saved || r.File != "mix.m3u" || !pointerIs(r.Count, 2) {
		t.Fatalf("overwrite reply = %+v", r)
	}
	if info, err := os.Stat(saved); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("saved mode = %v, %v", info, err)
	}
	if data, err := os.ReadFile(saved); err != nil ||
		!strings.HasPrefix(string(data), "#EXTM3U\n#EXTINF:-1,original\n") {
		t.Fatalf("saved playlist = %q, %v", data, err)
	}
	const relative = "relative.wav"
	writeBanTestAudio(t, filepath.Join(dir, relative))
	named := filepath.Join(dir, "relative.m3u")
	if err := writeM3U(named, []Track{{URL: relative, Title: "Allowed"}}); err != nil {
		t.Fatal(err)
	}
	addTestBan(t, d.bans, "blocked song", "")
	if r := jsonVerb(t, d, "restore", saved); r.Rev != 1 || r.File != "mix.m3u" || !pointerIs(r.Count, 1) {
		t.Fatalf("filtered restore = %+v", r)
	}
	if r := jsonVerb(t, d, "restore", named); r.Rev != 2 || r.File != "relative.m3u" || !pointerIs(r.Count, 1) {
		t.Fatalf("relative restore = %+v", r)
	}
	current := stateOf(t, d)
	if len(current.Queue) != 1 || current.Queue[0].URL != filepath.Join(dir, relative) ||
		!pointerIs(current.Now.Pos, 0) {
		t.Fatalf("state after named restore = %+v", current)
	}
	waitVerbSnapshot(t, filepath.Join(dir, relative))
	waitQueuedSnapshot(t, d)
	before, err := os.ReadFile(stateFile())
	if err != nil {
		t.Fatal(err)
	}
	banned := filepath.Join(dir, "banned.m3u")
	if err := writeM3U(banned, []Track{{URL: relative, Title: "blocked song"}}); err != nil {
		t.Fatal(err)
	}
	verbError(t, d, "queue untouched", "restore", banned)
	empty := filepath.Join(dir, "empty.m3u")
	if err := writeM3U(empty, nil); err != nil {
		t.Fatal(err)
	}
	verbError(t, d, "queue untouched", "restore", empty)
	if after := stateOf(t, d); !reflect.DeepEqual(current, after) {
		t.Fatalf("rejected restore changed queue from %+v to %+v", current, after)
	}
	if after, err := os.ReadFile(stateFile()); err != nil || string(after) != string(before) {
		t.Fatalf("rejected restore changed snapshot from %q to %q (%v)", before, after, err)
	}
	if artifacts, err := filepath.Glob(filepath.Join(playlistDir(), ".restore-*.m3u")); err != nil || len(artifacts) != 0 {
		t.Fatalf("leftover restore files = %v (%v)", artifacts, err)
	}
}

func waitVerbSnapshot(t *testing.T, currentURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if snap, err := loadSnapshot(stateFile()); err == nil &&
			snap.Pos >= 0 && snap.Pos < len(snap.Tracks) && snap.Tracks[snap.Pos].URL == currentURL {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("snapshot did not record %s as current", currentURL)
}

func waitQueuedSnapshot(t *testing.T, d *daemon) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		pending := d.snapQueued
		d.mu.Unlock()
		if !pending {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("queued snapshot did not finish")
}

func TestLocalizeEntryUnderLock(t *testing.T) {
	d, mpv := newVerbTestDaemon(t, testEntry(10, "current"), testEntry(20, "remote"), testEntry(30, "tail"))
	local := restoreAudio(t, 1)[0].URL
	mpv.mu.Lock()
	mpv.entries[2].Filename = local
	mpv.checkLock = func() {
		if d.mu.TryLock() {
			d.mu.Unlock()
			t.Error("localize wrote to mpv without the daemon lock")
		}
	}
	mpv.mu.Unlock()

	verbError(t, d, "currently playing", "localize", "10", local)
	verbError(t, d, "entry not found", "localize", "404", local)
	verbError(t, d, "absolute", "localize", "20", "relative.wav")
	before := stateOf(t, d)
	for _, failed := range []string{"playlist-move", "playlist-remove"} {
		mpv.mu.Lock()
		mpv.fail = failed
		mpv.mu.Unlock()
		verbError(t, d, "injected command error", "localize", "20", local, "--json")
		if after := stateOf(t, d); !reflect.DeepEqual(before, after) {
			t.Fatalf("%s failure left state %+v, want %+v", failed, after, before)
		}
	}

	reply := jsonVerb(t, d, "localize", "20", local)
	if reply.Rev != 1 || reply.EntryID == nil || *reply.EntryID == 20 ||
		reply.Out != "localized "+local {
		t.Fatalf("localize reply = %+v", reply)
	}
	after := stateOf(t, d)
	if len(after.Queue) != 3 || !pointerIs(after.Now.EntryID, 10) || !pointerIs(after.Now.Pos, 0) ||
		!pointerIs(after.Queue[2].EntryID, 30) || !pointerIs(after.Queue[1].EntryID, *reply.EntryID) ||
		after.Queue[1].URL != local {
		t.Fatalf("localized state = %+v", after)
	}
}

func TestDaemonVerbsScratchMPV(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	startRig(t)
	sock := startRigDaemon(t)
	call := func(cmd string, args ...string) string {
		t.Helper()
		out, err := controlCall(sock, cmd, args, 20*time.Second)
		if err != nil {
			t.Fatalf("%s %q: %v (%s)", cmd, args, err, out)
		}
		return out
	}
	getState := func() daemonState {
		t.Helper()
		return decodeVerbJSON[daemonState](t, call("state"))
	}
	mutate := func(cmd string, args ...string) verbReply {
		t.Helper()
		r := decodeVerbJSON[verbReply](t, call(cmd, append(args, "--json")...))
		if !r.OK || r.Out == "" {
			t.Fatalf("%s %q returned %+v", cmd, args, r)
		}
		return r
	}
	idArg := func(r verbReply) string {
		t.Helper()
		if r.EntryID == nil {
			t.Fatalf("missing entry_id in %+v", r)
		}
		return strconv.Itoa(*r.EntryID)
	}

	tracks := restoreAudio(t, 4)
	if s := getState(); s.Status != "idle" || !pointerIs(s.Count, 0) {
		t.Fatalf("initial state = %+v", s)
	}
	first := mutate("append", tracks[0].URL)
	second := mutate("append", tracks[1].URL)
	const remoteURL = "https://example.test/cache-source"
	remote := mutate("append", remoteURL, "Remote source")
	if first.Rev != 1 || second.Rev != 2 || remote.Rev != 3 {
		t.Fatalf("append revisions = %d, %d, %d", first.Rev, second.Rev, remote.Rev)
	}
	if r := mutate("pos", "id:"+idArg(second)); r.Rev != 4 || !pointerIs(r.Pos, 1) {
		t.Fatalf("jump by ID = %+v", r)
	}
	if s := getState(); !s.QueueOK || s.Status != "paused" || !pointerIs(s.Count, 3) ||
		!pointerIs(s.Now.EntryID, *second.EntryID) {
		t.Fatalf("state after jump = %+v", s)
	}

	if r := mutate("shuffle"); r.Rev != 5 {
		t.Fatalf("shuffle = %+v", r)
	}
	before := getState()
	remoteIdx := -1
	for i, e := range before.Queue {
		if pointerIs(e.EntryID, *remote.EntryID) {
			remoteIdx = i
		}
	}
	if remoteIdx < 0 || !pointerIs(before.Now.EntryID, *second.EntryID) {
		t.Fatalf("state after shuffle = %+v", before)
	}
	replacement := mutate("localize", idArg(remote), tracks[2].URL)
	after := getState()
	if replacement.Rev != 6 || len(after.Queue) != 3 || after.Queue[remoteIdx].URL != tracks[2].URL ||
		replacement.EntryID == nil || !pointerIs(after.Queue[remoteIdx].EntryID, *replacement.EntryID) ||
		!pointerIs(after.Now.EntryID, *second.EntryID) {
		t.Fatalf("localized state = %+v, reply = %+v", after, replacement)
	}
	if r := mutate("rm", "id:"+idArg(first)); r.Rev != 7 || !pointerIs(r.EntryID, *first.EntryID) {
		t.Fatalf("remove by ID = %+v", r)
	}
	path := filepath.Join(t.TempDir(), "scratch.m3u")
	if r := mutate("save", path); r.Rev != 7 || !pointerIs(r.Count, 2) || r.Path != path {
		t.Fatalf("save = %+v", r)
	}
	extra := mutate("append", tracks[3].URL)
	if extra.Rev != 8 {
		t.Fatalf("extra append = %+v", extra)
	}
	if r := mutate("restore", path); r.Rev != 9 || !pointerIs(r.Count, 2) {
		t.Fatalf("restore = %+v", r)
	}
	s := getState()
	if s.Rev != 9 || !pointerIs(s.Count, 2) || !pointerIs(s.Now.Pos, 0) || len(s.Queue) != 2 {
		t.Fatalf("restored state = %+v", s)
	}
	head, tail := s.Queue[0].EntryID, s.Queue[1].EntryID
	if head == nil || tail == nil || !pointerIs(s.Now.EntryID, *head) {
		t.Fatalf("restored current entry = %+v, queue = %+v", s.Now, s.Queue)
	}
	if r := mutate("prev"); r.Rev != 9 || !r.AtStart || !pointerIs(r.Moved, false) {
		t.Fatalf("prev at restored head = %+v", r)
	}
	mutate("pos", "id:"+strconv.Itoa(*tail))
	if r := mutate("prev"); r.Rev != 11 || !pointerIs(r.Moved, true) || !pointerIs(r.EntryID, *head) {
		t.Fatalf("prev from restored tail = %+v", r)
	}
	if r := mutate("skip"); r.Rev != 12 || !pointerIs(r.Moved, true) || !pointerIs(r.EntryID, *tail) {
		t.Fatalf("skip from restored head = %+v", r)
	}
	waitVerbSnapshot(t, s.Queue[1].URL)
}
