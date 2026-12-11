package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type playlistEntry struct {
	ID       int    `json:"id"`
	Filename string `json:"filename"`
	Title    string `json:"title"`
	Current  bool   `json:"current"`
	Playing  bool   `json:"playing"`
}

type daemon struct {
	sock   string
	ctl    string
	mu     sync.Mutex // one command at a time => single writer to mpv
	rev    uint64     // guarded by mu
	ipc    *ipcClient
	titles *titleCache
	bans   *banList

	// Acquire lifeMu after mu when both are needed. Generation changes
	// require both locks.
	lifeMu  sync.Mutex
	gen     uint64
	ipcGen  uint64
	instPid int

	restoreSeq uint64 // guarded by mu and lifeMu on writes, either on reads
	snapQueued bool   // guarded by mu

	snapMu      sync.Mutex
	snapFlight  bool
	lastGood    *Snapshot
	lastSnapErr error
	lastSnapAt  time.Time
}

func (d *daemon) bumpGen(pid int) {
	d.gen++
	d.instPid = pid
	d.ipcGen = d.gen
}

func (d *daemon) disconnectMPV() {
	if d.ipc != nil {
		d.ipc.Close()
		d.ipc = nil
	}
}

func (d *daemon) connect() error {
	if d.ipc != nil && d.ipcGen == d.gen {
		select {
		case <-d.ipc.closed:
		default:
			return nil
		}
	}
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	if err := d.connectMPV(); err != nil {
		return err
	}
	d.bumpGen(0) // Adopt an existing mpv whose PID we did not get from startMPV.
	return nil
}

// connectMPV attaches the IPC client with both mu and lifeMu held.
func (d *daemon) connectMPV() error {
	d.disconnectMPV()
	if !socketAlive(d.sock) {
		return fmt.Errorf("mpv not running (no socket %s) — dj start [playlist.m3u]", d.sock)
	}
	c, err := dialIPC(d.sock)
	if err != nil {
		return fmt.Errorf("mpv not running (no socket %s) — dj start [playlist.m3u]", d.sock)
	}
	d.ipc = c
	// keep the queue model fresh; ids are fixed by design (no generic framework).
	// One deadline for all four: a stuck mpv must not pin connect() forever.
	octx, ocancel := ctxTimeout(2 * time.Second)
	for i, name := range []string{"media-title", "playlist-pos", "pause", "playlist-count"} {
		_ = c.Observe(octx, i+1, name)
	}
	ocancel()
	// first connection of this daemon: fill in titles mpv never resolved
	go d.prefetchTitles(c)
	return nil
}

func (d *daemon) client() (*ipcClient, error) {
	if err := d.connect(); err != nil {
		return nil, err
	}
	return d.ipc, nil
}

func ctxTimeout(dur time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), dur)
}

func (d *daemon) playlist(c *ipcClient) ([]playlistEntry, error) {
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	return readPlaylist(ctx, c)
}

type mpvRawProperties interface {
	Prop(context.Context, string) (json.RawMessage, error)
}

func readPlaylist(ctx context.Context, v mpvView) ([]playlistEntry, error) {
	var raw json.RawMessage
	var err error
	if props, ok := v.(mpvRawProperties); ok {
		raw, err = props.Prop(ctx, "playlist")
	} else {
		var playlist string
		playlist, err = v.PropString(ctx, "playlist")
		raw = json.RawMessage(playlist)
	}
	if err != nil {
		return nil, err
	}
	var pl []playlistEntry
	if err := json.Unmarshal(raw, &pl); err != nil {
		return nil, err
	}
	if pl == nil {
		return nil, errors.New("playlist unavailable")
	}
	return pl, nil
}

func (d *daemon) pos(c mpvView) (int, error) {
	ctx, cancel := ctxTimeout(3 * time.Second)
	defer cancel()
	return jumpPosition(ctx, c)
}

func (d *daemon) paused(c *ipcClient) (bool, error) {
	ctx, cancel := ctxTimeout(3 * time.Second)
	defer cancel()
	b, err := c.PropBool(ctx, "pause")
	if err != nil {
		return false, err
	}
	return b, nil
}

// titleOf resolves the best display title for an entry: mpv's own (when it
// loaded the track), then the yt-dlp cache, then nothing.
func (d *daemon) titleOf(e playlistEntry) string {
	if e.Title != "" && e.Title != "unknown" && !strings.HasPrefix(e.Title, "watch?v=") {
		return e.Title
	}
	if d.titles != nil {
		if t := d.titles.get(e.Filename); t != "" {
			return t
		}
	}
	return ""
}

// isYouTubeURL reports whether an entry is something yt-dlp can name.
func isYouTubeURL(name string) bool {
	return strings.Contains(name, "youtube.com/") || strings.Contains(name, "youtu.be/")
}

// prefetchTitles fills the cache for entries mpv has not resolved yet.
// Bounded: one burst of at most prefetchBurst goroutines per call, and only
// YouTube entries (local files would just burn a yt-dlp process each).
func (d *daemon) prefetchTitles(c *ipcClient) {
	if d.titles == nil {
		return
	}
	pl, err := d.playlist(c)
	if err != nil {
		return
	}
	const prefetchBurst = 20
	started := 0
	for _, e := range pl {
		if started >= prefetchBurst {
			return
		}
		if !isYouTubeURL(e.Filename) || d.titleOf(e) != "" {
			continue
		}
		started++
		go d.titles.resolve(e.Filename)
	}
}

func mmss(secs float64) string {
	if secs < 0 {
		secs = 0
	}
	s := int(secs)
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func truncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ---------- verbs ----------

// resolveOutsideMu does a verb's subprocess work (yt-dlp) before the daemon
// mutex is taken, so a slow lookup never blocks `dj now`. It returns the
// possibly rewritten request plus a finished reply when the verb was answered
// here. Everything else falls through to dispatch under d.mu.
func (d *daemon) resolveOutsideMu(req ctlRequest) (ctlRequest, *ctlReply) {
	switch req.Cmd {
	case "append":
		args, _ := verbArgs(req.Cmd, req.Args)
		if len(args) >= 1 && len(args) <= 2 && isHTTPURL(args[0]) && d.bans != nil && d.bans.hasBans() {
			title := ""
			if len(args) == 2 {
				title = strings.TrimSpace(args[1])
			}
			if title == "" || title == "unknown" {
				d.resolveURLTitle(args[0])
			}
		}
	case "add", "ban":
		if len(req.Args) == 0 {
			return req, nil
		}
		query := strings.TrimSpace(strings.Join(req.Args, " "))
		if strings.HasPrefix(query, "http") {
			// The tab-delimited title in a ban request comes from this hook.
			if req.Cmd == "ban" {
				query, _, _ = strings.Cut(query, "\t")
				query = strings.TrimSpace(query)
			}
			title := d.resolveURLTitle(query)
			if title == "" && (req.Cmd == "ban" || d.bans != nil && d.bans.hasBans()) {
				return req, &ctlReply{ID: req.ID, Err: unresolvedBanTitle(query).Error()}
			}
			if req.Cmd == "ban" {
				req.Args = []string{query + "\t" + title}
			} else {
				req.Args = []string{query}
			}
			return req, nil
		}
		if req.Cmd == "add" {
			url, err := d.prepareAdd(query)
			if err != nil {
				return req, &ctlReply{ID: req.ID, Err: err.Error()}
			}
			req.Args = []string{url}
			return req, nil
		}
		// A queue number needs no search lookup.
		if _, err := strconv.Atoi(strings.TrimSpace(req.Args[0])); err == nil {
			return req, nil
		}
		id, title, err := ytResolve(query)
		if err != nil {
			return req, &ctlReply{ID: req.ID, Err: "no match for: " + query}
		}
		url := "https://www.youtube.com/watch?v=" + id
		if d.titles != nil {
			d.titles.set(url, title)
		}
		req.Args = []string{url + "\t" + title}
		return req, nil
	case "search":
		if len(req.Args) == 0 {
			return req, &ctlReply{ID: req.ID, Err: "usage: dj search <words...>"}
		}
		out, err := ytSearch(strings.Join(req.Args, " "), 5)
		if err != nil {
			return req, &ctlReply{ID: req.ID, Err: err.Error()}
		}
		return req, &ctlReply{ID: req.ID, Out: out}
	}
	return req, nil
}

func unresolvedBanTitle(url string) error {
	return fmt.Errorf("can't verify ban list (title unresolved for %s) — retry or ban by id", url)
}

func (d *daemon) resolveURLTitle(url string) string {
	titles := d.titles
	if titles == nil {
		return ""
	}
	if title := titles.get(url); title != "" && title != "unknown" {
		return title
	}
	ctx, cancel := ctxTimeout(20 * time.Second)
	defer cancel()
	select {
	case titles.sem <- struct{}{}:
	case <-ctx.Done():
		return ""
	}
	if title := titles.get(url); title != "" && title != "unknown" {
		<-titles.sem
		return title
	}
	// Wait for the title or the same deadline used by the subprocess.
	resolved := make(chan string, 1)
	go func() {
		defer func() { <-titles.sem }()
		if titles.resolveFn != nil {
			resolved <- strings.TrimSpace(titles.lookupTitle(url))
			return
		}
		out, err := exec.CommandContext(ctx, "yt-dlp", "--no-warnings", "--get-title", "--no-playlist", url).Output()
		if err != nil {
			resolved <- ""
			return
		}
		line, _, _ := strings.Cut(string(out), "\n")
		resolved <- strings.TrimSpace(line)
	}()
	select {
	case title := <-resolved:
		if title == "" || title == "unknown" {
			return ""
		}
		titles.set(url, title)
		return title
	case <-ctx.Done():
		return ""
	}
}

// prepareAdd turns a search query into a canonical watch URL and seeds the
// title cache with the name the search already paid for.
func (d *daemon) prepareAdd(query string) (string, error) {
	id, title, err := ytResolve(query)
	if err != nil {
		return "", fmt.Errorf("no match for: %s", query)
	}
	url := "https://www.youtube.com/watch?v=" + id
	if d.titles != nil && title != "" {
		d.titles.set(url, title)
	}
	return url, nil
}

func (d *daemon) handle(req ctlRequest) (ctlReply, func(ctlReply) ctlReply) {
	// Run executes continuations after releasing mu.
	switch req.Cmd {
	case "stop":
		rep, after := d.stopBegin(req.ID)
		return rep, after
	case "pos":
		args, asJSON := verbArgs(req.Cmd, req.Args)
		return d.jumpBegin(req.ID, args, asJSON)
	case "restore":
		return d.restoreBegin(req.ID, req.Args...)
	}
	out, err := d.dispatch(req.Cmd, req.Args)
	rep := ctlReply{ID: req.ID, Out: out}
	if err != nil {
		rep.Err = err.Error()
	}
	return rep, nil
}

func (d *daemon) dispatch(cmd string, args []string) (string, error) {
	args, asJSON := verbArgs(cmd, args)
	switch cmd {
	case "ping":
		return "pong", nil
	case "status":
		return d.status()
	case "state":
		return d.state()
	case "now":
		return d.now()
	case "list":
		return d.list()
	case "add":
		if len(args) == 0 {
			return "", errors.New("usage: dj add <url|search words...>")
		}
		return d.add(strings.Join(args, " "))
	case "append":
		return d.appendEntry(args, asJSON)
	case "search":
		// Run() serves search outside d.mu; this keeps the verb contract in one place.
		return d.search(args)
	case "vol":
		return d.volume(args)
	case "rm":
		return d.remove(args, asJSON)
	case "pos":
		return d.jumpArgs(args, asJSON)
	case "skip":
		return d.skip(asJSON)
	case "prev":
		return d.prev(asJSON)
	case "shuffle":
		return d.shuffle(asJSON)
	case "localize":
		return d.localize(args, asJSON)
	case "pause":
		return d.setPause(true)
	case "play":
		return d.setPause(false)
	case "save":
		switch {
		case len(args) == 0:
			return d.save("", false, asJSON)
		case len(args) == 1 && args[0] != "--overwrite":
			return d.save(args[0], false, asJSON)
		case len(args) == 2 && args[1] == "--overwrite":
			return d.save(args[0], true, asJSON)
		default:
			return "", errors.New("usage: dj save [path] [--overwrite]")
		}
	case "start":
		pl := ""
		if len(args) > 0 {
			pl = args[0]
		}
		return d.start(pl)
	case "stop":
		return d.stop()
	case "ban":
		if len(args) == 0 {
			return "", errors.New("usage: dj ban <n|words>   (n = number from dj list)")
		}
		return d.banEntry(args)
	case "unban":
		if len(args) == 0 {
			return d.bansList()
		}
		return d.unban(args[0])
	case "bans":
		return d.bansList()
	default:
		return "", fmt.Errorf("unknown command %q", cmd)
	}
}

func (d *daemon) status() (string, error) {
	c, err := d.client()
	if err != nil {
		return "mpv not running\n" + d.snapshotStatus(), nil
	}
	ctx, cancel := ctxTimeout(3 * time.Second)
	defer cancel()
	pid, err := c.PropInt(ctx, "pid")
	if err != nil {
		return "mpv not running\n" + d.snapshotStatus(), nil
	}
	return fmt.Sprintf("mpv running (pid %d), socket ok\n%s", pid, d.snapshotStatus()), nil
}

type nowState struct {
	Pos, Count     int
	PosOK, CountOK bool
	Title          string
	TitleOK        bool
	Cur, Dur       float64
	CurOK, DurOK   bool
	Paused         bool
	PausedOK       bool
}

func formatNow(s nowState) (string, error) {
	if !s.PosOK {
		return "", errors.New("mpv state unavailable: playlist-pos read failed")
	}
	if s.Pos < 0 {
		if s.CountOK {
			return fmt.Sprintf("IDLE  no track loaded (queue: %d)", s.Count), nil
		}
		return "IDLE  no track loaded", nil
	}

	state := "UNKNOWN"
	if s.PausedOK {
		state = "PLAYING"
		if s.Paused {
			state = "PAUSED"
		}
	}
	count := "?"
	if s.CountOK {
		count = strconv.Itoa(s.Count)
	}
	cur, dur := "--:--", "--:--"
	if s.CurOK {
		cur = mmss(s.Cur)
	}
	if s.DurOK {
		dur = mmss(s.Dur)
	}
	title := "(unknown)"
	if s.TitleOK {
		title = s.Title
	}
	return fmt.Sprintf("%s  [%d/%s]  %s/%s  %s", state, s.Pos+1, count, cur, dur, title), nil
}

func (d *daemon) now() (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()

	var s nowState
	s.Pos, err = c.PropInt(ctx, "playlist-pos")
	s.PosOK = err == nil
	if !s.PosOK {
		return formatNow(s)
	}
	s.Count, err = c.PropInt(ctx, "playlist-count")
	s.CountOK = err == nil
	if s.Pos < 0 {
		return formatNow(s)
	}

	s.Title, err = c.PropString(ctx, "media-title")
	s.TitleOK = err == nil && s.Title != "" && s.Title != "unknown" && !strings.HasPrefix(s.Title, "watch?v=")
	if !s.TitleOK {
		if pl, err := d.playlist(c); err == nil && s.Pos < len(pl) {
			s.Title = d.titleOf(pl[s.Pos])
			s.TitleOK = s.Title != ""
		}
	}
	s.Cur, err = c.PropFloat(ctx, "time-pos")
	s.CurOK = err == nil
	s.Dur, err = c.PropFloat(ctx, "duration")
	s.DurOK = err == nil
	s.Paused, err = c.PropBool(ctx, "pause")
	s.PausedOK = err == nil
	return formatNow(s)
}

func (d *daemon) list() (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	return d.listEntries(c, pl), nil
}

func (d *daemon) listEntries(c mpvView, pl []playlistEntry) string {
	pos, posErr := d.pos(c)
	var b strings.Builder
	if posErr == nil && pos == -1 {
		b.WriteString("(idle)\n")
	}
	for i, e := range pl {
		prefix := " "
		if posErr == nil && pos >= 0 && i == pos {
			prefix = "▶"
		}
		title := d.titleOf(e)
		if title == "" {
			title = "(loading) " + e.Filename
		}
		b.WriteString(truncRunes(prefix+" "+fmt.Sprintf("%d. ", i+1)+title, 90))
		b.WriteString("\n")
	}
	if posErr != nil {
		b.WriteString("(current position unknown)")
	}
	return strings.TrimRight(b.String(), "\n")
}

// search is the in-mutex fallback for the "search" verb; Run() serves it
// outside the lock via resolveOutsideMu.
func (d *daemon) search(args []string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("usage: dj search <words...>")
	}
	return ytSearch(strings.Join(args, " "), 5)
}

// volume reports or sets mpv's volume. Args accept an absolute 0-100 or a
// signed delta (+10 / -10); the result is always clamped into 0-100.
func (d *daemon) volume(args []string) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	cur, err := c.PropFloat(ctx, "volume")
	if err != nil {
		return "", fmt.Errorf("mpv volume unavailable: %v", err)
	}
	spec := ""
	if len(args) > 0 {
		spec = strings.TrimSpace(args[0])
	}
	if spec == "" {
		return fmt.Sprintf("volume: %d", int(math.Round(cur))), nil
	}
	next, perr := strconv.ParseFloat(spec, 64)
	if perr != nil || math.IsNaN(next) || math.IsInf(next, 0) {
		// ParseFloat accepts "NaN"/"Inf"; json.Marshal would then fail with an
		// opaque encoding error, so reject non-finite input as a usage error.
		return "", errors.New("usage: dj vol [0-100|+n|-n]")
	}
	if spec[0] == '+' || spec[0] == '-' {
		next += cur
	}
	if next < 0 {
		next = 0
	}
	if next > 100 {
		next = 100
	}
	if _, errstr, err := c.Call(ctx, "set_property", "volume", next); err != nil {
		return "", err
	} else if errstr != "" && errstr != "success" {
		return "", errors.New(errstr)
	}
	d.rev++
	return fmt.Sprintf("volume: %d", int(math.Round(next))), nil
}

func (d *daemon) add(query string) (string, error) {
	url := query
	if !strings.HasPrefix(query, "http") {
		var err error
		url, err = d.prepareAdd(query)
		if err != nil {
			return "", err
		}
	}
	title := ""
	if d.titles != nil {
		title = strings.TrimSpace(d.titles.get(url))
		if title == "unknown" {
			title = ""
		}
	}
	// Recheck under d.mu in case a ban landed during the title lookup.
	if d.bans != nil {
		if e := d.bans.match(title, url); e != nil {
			return "", errors.New(bannedBrief(*e))
		}
		if title == "" && d.bans.hasBans() {
			return "", unresolvedBanTitle(url)
		}
	}
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(30 * time.Second)
	defer cancel()
	_, errstr, err := c.Call(ctx, "loadfile", url, "append")
	if err != nil {
		return "", err
	}
	if errstr != "" && errstr != "success" {
		return "", fmt.Errorf("append failed: %s", errstr)
	}
	d.rev++
	d.snapshot()
	if title != "" {
		return "queued: " + title, nil
	}
	return "queued: " + url, nil
}

func (d *daemon) remove(args []string, asJSON bool) (string, error) {
	target, err := parseEntryTarget(args, "usage: dj rm <n>   (n = number from dj list)")
	if err != nil {
		return "", err
	}
	c, err := d.client()
	if err != nil {
		return "", err
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	idx, err := target.index(pl)
	if err != nil {
		return "", err
	}
	e := pl[idx]
	title := e.Title
	if title == "" {
		title = e.Filename
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	defer cancel()
	pos, err := jumpPosition(ctx, c)
	if err != nil {
		return "", err
	}
	if idx == pos || e.Current || e.Playing {
		return "", errors.New("cannot remove the currently playing track")
	}
	if _, errstr, err := c.Call(ctx, "playlist-remove", idx); err != nil {
		return "", err
	} else if errstr != "" && errstr != "success" {
		return "", errors.New(errstr)
	}
	d.rev++
	d.snapshot()
	return (verbReply{Rev: d.rev, Out: fmt.Sprintf("removed #%d: %s", idx+1, title), EntryID: entryID(e)}).output(asJSON)
}

type jumpTarget struct {
	Idx   int
	ID    int
	File  string
	Title string
}

var (
	errJumpTimeout     = errors.New("timed out verifying jump")
	errJumpTargetMoved = errors.New("playlist entry changed")
)

func jumpPosition(ctx context.Context, v mpvView) (int, error) {
	props, ok := v.(mpvRawProperties)
	if !ok {
		return v.PropInt(ctx, "playlist-pos")
	}
	raw, err := props.Prop(ctx, "playlist-pos")
	if err != nil {
		return -1, err
	}
	// A null position must not be decoded as position zero.
	var pos *int
	if err := json.Unmarshal(raw, &pos); err != nil {
		return -1, err
	}
	if pos == nil {
		return -1, errors.New("playlist position unavailable")
	}
	return *pos, nil
}

func verifyJump(v mpvView, want jumpTarget, budget time.Duration) (int, error) {
	ctx, cancel := ctxTimeout(budget)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	actual := -1
	for ctx.Err() == nil {
		if cur, err := jumpPosition(ctx, v); err == nil {
			actual = cur
			if cur == want.Idx {
				pl, err := readPlaylist(ctx, v)
				if ctx.Err() != nil {
					return actual, errJumpTimeout
				}
				if err != nil {
					return actual, fmt.Errorf("read playlist: %w", err)
				}
				if cur < 0 || cur >= len(pl) || pl[cur].Filename != want.File ||
					(want.ID != 0 && pl[cur].ID != want.ID) {
					return actual, errJumpTargetMoved
				}
				return actual, nil
			}
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return actual, errJumpTimeout
}

func (d *daemon) jumpBegin(id int, args []string, asJSON bool) (ctlReply, func(ctlReply) ctlReply) {
	target, err := parseEntryTarget(args, "usage: dj pos <n>")
	if err != nil {
		return ctlReply{ID: id, Err: err.Error()}, nil
	}
	c, err := d.client()
	if err != nil {
		return ctlReply{ID: id, Err: err.Error()}, nil
	}
	pl, perr := d.playlist(c)
	if perr != nil {
		return ctlReply{ID: id, Err: perr.Error()}, nil
	}
	idx, err := target.index(pl)
	if err != nil {
		return ctlReply{ID: id, Err: err.Error()}, nil
	}
	n, entry := idx+1, pl[idx]
	want := jumpTarget{Idx: idx, File: entry.Filename, ID: entry.ID, Title: d.entryLabel(entry)}
	moved := false
	if asJSON {
		before, err := d.pos(c)
		moved = err == nil && before != idx
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	_, errstr, cerr := c.Call(ctx, "set_property", "playlist-pos", want.Idx)
	cancel()
	if cerr != nil {
		return ctlReply{ID: id, Err: cerr.Error()}, nil
	}
	if errstr != "" && errstr != "success" {
		return ctlReply{ID: id, Err: errstr}, nil
	}
	// Account for the accepted write before another request can observe it.
	d.rev++
	rev := d.rev
	d.snapshotLater()
	return ctlReply{ID: id}, func(rep ctlReply) ctlReply {
		// The captured connection stays bound to the original mpv instance.
		actual, err := verifyJump(c, want, 600*time.Millisecond)
		if err == nil {
			out, err := (verbReply{Rev: rev, EntryID: entryID(entry), Pos: &actual, Title: want.Title, Moved: &moved,
				Out: fmt.Sprintf("jumped to #%d: %s", n, want.Title)}).output(asJSON)
			if err != nil {
				rep.Err = err.Error()
			}
			rep.Out = out
		} else if actual < 0 {
			rep.Err = fmt.Sprintf("jumped: position unavailable, expected #%d (%v)", n, err)
		} else {
			rep.Err = fmt.Sprintf("jumped: position is #%d, expected #%d (%v)", actual+1, n, err)
		}
		return rep
	}
}

func (d *daemon) jumpArgs(args []string, asJSON bool) (string, error) {
	rep, after := d.jumpBegin(0, args, asJSON)
	return finishJump(rep, after)
}

func finishJump(rep ctlReply, after func(ctlReply) ctlReply) (string, error) {
	if after != nil {
		rep = after(rep)
	}
	if rep.Err != "" {
		return rep.Out, errors.New(rep.Err)
	}
	return rep.Out, nil
}

func (d *daemon) jump(ns string) (string, error) {
	d.mu.Lock()
	rep, after := d.jumpBegin(0, []string{ns}, false)
	d.mu.Unlock()
	return finishJump(rep, after)
}

func (d *daemon) skip(asJSON bool) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	bctx, bcancel := ctxTimeout(5 * time.Second)
	before, berr := jumpPosition(bctx, c)
	count, cerr := readProperty[int](bctx, c, "playlist-count")
	befTitle, _ := c.PropString(bctx, "media-title")
	bcancel()
	atEnd := berr == nil && cerr == nil && before >= 0 && before == count-1
	pos := before
	if berr != nil {
		pos = -1
	}
	moved := false
	reply := verbReply{Rev: d.rev, Pos: &pos, Moved: &moved}
	end := func() (string, error) {
		d.snapshotLater()
		reply.AtEnd, reply.Out = true, "skipped → (end of queue)"
		return reply.output(asJSON)
	}

	ctx, cancel := ctxTimeout(10 * time.Second)
	_, errstr, err := c.Call(ctx, "playlist-next", "weak")
	cancel()
	if err != nil || (errstr != "" && errstr != "success") {
		if atEnd { // mpv has nowhere to go: that is the end of the queue, not a failure
			return end()
		}
		if err != nil {
			return "", err
		}
		return "", errors.New(errstr)
	}

	// poll instead of a blind sleep: mpv switches entries in tens of ms, so
	// this returns as soon as the position moves and never waits longer than
	// ~400ms when it does not.
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		pctx, pcancel := ctxTimeout(time.Second)
		p, perr := jumpPosition(pctx, c)
		pcancel()
		if perr == nil {
			pos = p
		}
		if berr == nil && perr == nil && p >= 0 && p != before {
			moved = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if moved || berr == nil && pos != before {
		d.rev++
		reply.Rev = d.rev
	}
	if !moved && atEnd {
		return end()
	}

	// the new entry needs a moment to demux before it has a title; poll until
	// media-title CHANGES from the one we saw before the skip — a stale title
	// is worse than a slow reply.
	title := ""
	deadline = time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		tctx, tcancel := ctxTimeout(time.Second)
		got, _ := c.PropString(tctx, "media-title")
		tcancel()
		if got != "" && got != "unknown" && !strings.HasPrefix(got, "watch?v=") && got != befTitle {
			title = got
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if title == "" || asJSON {
		if pl, perr := d.playlist(c); perr == nil {
			if p, err := d.pos(c); err == nil && p >= 0 && p < len(pl) {
				reply.EntryID = entryID(pl[p])
				if title == "" {
					title = d.entryLabel(pl[p])
				}
			}
		}
	}
	// persistence is not worth making the reply wait
	d.snapshotLater()
	if title == "" {
		title = "(unknown)"
	}
	reply.Title, reply.Out = title, "skipped → "+title
	if asJSON && !moved {
		reply.Out = "next track did not apply"
	}
	return reply.output(asJSON)
}

func (d *daemon) setPause(p bool) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	defer cancel()
	if _, errstr, err := c.Call(ctx, "set_property", "pause", p); err != nil {
		return "", err
	} else if errstr != "" && errstr != "success" {
		return "", errors.New(errstr)
	}
	d.rev++
	d.snapshot()
	if p {
		return "paused", nil
	}
	return "playing", nil
}

func (d *daemon) save(path string, overwrite, asJSON bool) (string, error) {
	explicit := path != ""
	exists := fmt.Errorf("playlist exists: %s", filepath.Base(path))
	if explicit && !overwrite {
		_, err := os.Lstat(path)
		if err == nil {
			return "", exists
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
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
	if path == "" {
		path = filepath.Join(playlistDir(), "dj-"+time.Now().Format("20060102-1504")+".m3u")
	}
	tracks := make([]Track, 0, len(pl))
	for _, e := range pl {
		tracks = append(tracks, Track{URL: e.Filename, Title: d.titleOf(e)})
	}
	if explicit {
		err = writeNamedM3U(path, tracks, overwrite)
		if !overwrite && errors.Is(err, os.ErrExist) {
			return "", exists
		}
	} else {
		err = writeM3U(path, tracks)
	}
	if err != nil {
		return "", err
	}
	n := len(tracks)
	return (verbReply{Rev: d.rev, Out: fmt.Sprintf("saved: %s (%d tracks)", path, n),
		File: filepath.Base(path), Path: path, Count: &n}).output(asJSON)
}

func (d *daemon) start(playlist string) (string, error) {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	pid, err := startMPV(d.sock, playlist)
	if pid != 0 {
		// A spawned mpv can bind late even when its startup wait times out.
		d.bumpGen(pid)
		d.disconnectMPV()
	}
	if err != nil {
		if errors.Is(err, errAlreadyRunning) {
			return "", errors.New("mpv already running")
		}
		return "", fmt.Errorf("mpv failed to start: %v (see %s)", err, mpvLogPath())
	}
	if err := d.connectMPV(); err != nil {
		return "", err
	}
	d.rev++
	d.persistSnapshot(d.ipc, playlist == "", "")
	if d.ipc != nil {
		go d.prefetchTitles(d.ipc)
	}
	return fmt.Sprintf("mpv up (pid %d)", d.instPid), nil
}

func (d *daemon) stopBegin(id int) (ctlReply, func(ctlReply) ctlReply) {
	c, err := d.client()
	if err != nil {
		return ctlReply{ID: id, Out: "mpv stopped"}, nil
	}
	d.lifeMu.Lock()
	// Autosave before the queue evaporates.
	autosave := filepath.Join(playlistDir(), ".autosave.m3u")
	saveErr := d.saveQuiet(autosave)
	ctx, cancel := ctxTimeout(3 * time.Second)
	_, _, _ = c.Call(ctx, "quit")
	cancel()
	d.rev++
	d.bumpGen(0)
	d.disconnectMPV()
	gen, sock := d.gen, d.sock
	d.lifeMu.Unlock()

	return ctlReply{ID: id}, func(rep ctlReply) ctlReply {
		d.lifeMu.Lock()
		defer d.lifeMu.Unlock()
		if d.gen != gen {
			return ctlReply{ID: rep.ID, Err: "stop superseded by a newer mpv"}
		}
		ctx, cancel := ctxTimeout(5 * time.Second)
		defer cancel()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for probeMPVSocket(ctx, sock) == nil && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
		if ctx.Err() != nil {
			return ctlReply{ID: rep.ID, Err: errors.Join(errors.New("mpv still running after quit"), saveErr).Error()}
		}
		if d.gen != gen {
			return ctlReply{ID: rep.ID, Err: "stop superseded by a newer mpv"}
		}
		if err := clearStaleSock(sock); err != nil {
			if errors.Is(err, errAlreadyRunning) {
				err = errors.New("mpv still running after quit")
			}
			return ctlReply{ID: rep.ID, Err: errors.Join(err, saveErr).Error()}
		}
		rep.Out = "mpv stopped"
		if saveErr != nil {
			rep.Err = saveErr.Error()
		}
		return rep
	}
}

func (d *daemon) stop() (string, error) {
	rep, after := d.stopBegin(0)
	if after != nil {
		rep = after(rep)
	}
	if rep.Err != "" {
		return rep.Out, errors.New(rep.Err)
	}
	return rep.Out, nil
}

func (d *daemon) saveQuiet(path string) error {
	return d.persistSnapshot(d.ipc, true, path)
}

var (
	errRestoreAllBanned  = errors.New("snapshot has no playable tracks (all banned); queue untouched")
	errRestoreSuperseded = errors.New("restore superseded by a newer restore")
	errRestoreRestarted  = errors.New("mpv restarted during restore")
)

type restorePlan struct {
	gen, seq uint64
	count    int
	want     jumpTarget
	timePos  float64
	paused   bool
	fallback string
	warning  string
	tracks   []Track // full verification for a named playlist
}

type restoreMPV interface {
	mpvView
	Call(context.Context, ...any) (json.RawMessage, string, error)
}

func (d *daemon) restoreBegin(id int, args ...string) (ctlReply, func(ctlReply) ctlReply) {
	args, asJSON := verbArgs("restore", args)
	fail := func(err error) (ctlReply, func(ctlReply) ctlReply) {
		return ctlReply{ID: id, Err: err.Error()}, nil
	}
	plan := restorePlan{}
	var snap Snapshot
	var err error
	var source string
	switch len(args) {
	case 0:
		snap, err = loadSnapshot(stateFile())
	case 1:
		if !strings.EqualFold(filepath.Ext(args[0]), ".m3u") {
			return fail(errors.New("restore path must be an .m3u file"))
		}
		source, err = filepath.Abs(args[0])
		if err != nil {
			return fail(err)
		}
		info, err := os.Stat(source)
		if err != nil {
			return fail(err)
		}
		if !info.Mode().IsRegular() {
			return fail(errors.New("restore path must be a regular .m3u file"))
		}
		snap.Tracks, err = loadM3U(source)
		if err != nil {
			return fail(err)
		}
		if len(snap.Tracks) == 0 {
			return fail(errors.New("playlist has no tracks; queue untouched"))
		}
	default:
		return fail(errors.New("usage: dj restore [path]"))
	}
	if source == "" && (err != nil || len(snap.Tracks) == 0) {
		// stop writes an M3U that can recover a missing or empty snapshot.
		auto := filepath.Join(playlistDir(), ".autosave.m3u")
		tracks, aerr := loadM3U(auto)
		if aerr != nil || len(tracks) == 0 {
			if err != nil {
				return fail(fmt.Errorf("no snapshot at %s", stateFile()))
			}
			return fail(errors.New("snapshot is empty"))
		}
		snap = Snapshot{Tracks: tracks}
		plan.fallback = " (from .autosave.m3u)"
	}

	banned := func(t Track) bool {
		return d.bans != nil && d.bans.match(t.Title, t.URL) != nil
	}
	pos := snap.Pos
	validPos := pos >= 0 && pos < len(snap.Tracks)
	if !validPos {
		pos = 0
	}
	currentBanned := validPos && banned(snap.Tracks[pos])
	keep, newPos := filterBannedTracks(snap.Tracks, pos, banned)
	if len(keep) == 0 {
		return fail(errRestoreAllBanned)
	}
	if newPos < 0 {
		newPos = 0
		currentBanned = true
	}
	if currentBanned {
		plan.warning = fmt.Sprintf("restore: current track was banned, starting at #%d", newPos+1)
	} else if validPos {
		plan.timePos = snap.TimePos
	}

	path, err := filepath.Abs(filepath.Join(playlistDir(), ".restore.m3u"))
	if err != nil {
		return fail(err)
	}
	base := filepath.Dir(path)
	if source != "" {
		base = filepath.Dir(source)
		plan.tracks = keep
	}
	// Resolve relative entries against the original M3U before staging it.
	for i := range keep {
		name := keep[i].URL
		if name != "" && !filepath.IsAbs(name) && !strings.Contains(name, "://") {
			keep[i].URL = filepath.Join(base, name)
		}
	}
	plan.count = len(keep)
	plan.want = jumpTarget{Idx: newPos, File: keep[newPos].URL}
	plan.paused = snap.Paused
	var c *ipcClient
	// A cold restore can be launching with just lifeMu held. Probe after it
	// releases the lock so this restore can replace the queue it just loaded.
	d.lifeMu.Lock()
	running := socketAlive(d.sock)
	d.lifeMu.Unlock()
	if running {
		c, err = d.client()
		if err != nil {
			return fail(err)
		}
	}
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	if source != "" {
		path, err = stageRestoreM3U(filepath.Dir(path), keep)
	} else {
		err = writeM3U(path, keep)
	}
	if err != nil {
		return fail(err)
	}
	d.restoreSeq++
	plan.gen, plan.seq = d.gen, d.restoreSeq
	if c != nil {
		ctx, cancel := ctxTimeout(20 * time.Second)
		err = restoreCall(ctx, c, "loadlist", path, "replace")
		cancel()
		if err != nil {
			if source != "" {
				_ = os.Remove(path)
			}
			return fail(fmt.Errorf("load restore playlist: %w", err))
		}
	}
	return ctlReply{ID: id}, func(rep ctlReply) ctlReply {
		if source != "" {
			defer os.Remove(path)
		}
		client := c
		if client == nil {
			var err error
			client, err = d.startRestore(&plan, path)
			if err != nil {
				rep.Err = err.Error()
				return rep
			}
		}
		rep = d.finishRestore(rep, client, plan)
		if rep.Err == "" {
			err := d.restoreAction(plan, func() error {
				d.rev++
				go d.prefetchTitles(client)
				d.snapshotLater()
				reply := verbReply{Rev: d.rev, Out: rep.Out}
				if source != "" {
					reply.File, reply.Path, reply.Count = filepath.Base(source), source, &plan.count
				}
				var err error
				rep.Out, err = reply.output(asJSON)
				return err
			})
			if err != nil {
				rep.Out, rep.Err = "", err.Error()
			}
		}
		return rep
	}
}

// startRestore waits for the launched player without holding mu. It publishes
// the connection under both locks once the socket is ready.
func (d *daemon) startRestore(plan *restorePlan, path string) (*ipcClient, error) {
	d.lifeMu.Lock()
	if err := d.checkRestore(*plan); err != nil {
		d.lifeMu.Unlock()
		return nil, err
	}
	pid, startErr := startMPV(d.sock, path)
	d.lifeMu.Unlock()

	d.mu.Lock()
	defer d.mu.Unlock()
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()
	if err := d.checkRestore(*plan); err != nil {
		return nil, err
	}
	if pid != 0 {
		d.bumpGen(pid)
		d.disconnectMPV()
		plan.gen = d.gen
	}
	if startErr != nil {
		return nil, fmt.Errorf("mpv failed to start: %v (see %s)", startErr, mpvLogPath())
	}
	if err := d.connectMPV(); err != nil {
		return nil, err
	}
	return d.ipc, nil
}

// checkRestore runs with mu or lifeMu held.
func (d *daemon) checkRestore(plan restorePlan) error {
	if d.gen != plan.gen {
		return errRestoreRestarted
	}
	if d.restoreSeq != plan.seq {
		return errRestoreSuperseded
	}
	return nil
}

// Restore polls outside the locks. Serialize a check and the subsequent write
// with daemon commands so a confirmed target cannot be moved by another verb
// between the final check and the seek.
func (d *daemon) restoreAction(plan restorePlan, action func() error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.checkRestore(plan); err != nil {
		return err
	}
	if action == nil {
		return nil
	}
	return action()
}

func isRestoreInterrupted(err error) bool {
	return errors.Is(err, errRestoreRestarted) || errors.Is(err, errRestoreSuperseded)
}

func (d *daemon) finishRestore(rep ctlReply, c restoreMPV, plan restorePlan) ctlReply {
	fail := func(err error) ctlReply {
		rep.Err = err.Error()
		return rep
	}
	_, err := pollRestore(20*time.Second, func(ctx context.Context) (bool, error) {
		if err := d.restoreAction(plan, nil); err != nil {
			return false, err
		}
		if plan.tracks == nil {
			count, err := c.PropInt(ctx, "playlist-count")
			return count == plan.count, err
		}
		pl, err := readPlaylist(ctx, c)
		if err != nil || len(pl) != len(plan.tracks) {
			return false, err
		}
		for i, track := range plan.tracks {
			if pl[i].Filename != track.URL {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		if isRestoreInterrupted(err) {
			return fail(err)
		}
		return fail(fmt.Errorf("wait for restore playlist: %w", err))
	}
	if err := d.restoreAction(plan, func() error {
		ctx, cancel := ctxTimeout(5 * time.Second)
		defer cancel()
		return restoreCall(ctx, c, "set_property", "playlist-pos", plan.want.Idx)
	}); err != nil {
		if isRestoreInterrupted(err) {
			return fail(err)
		}
		return fail(fmt.Errorf("set playlist-pos to #%d: %w", plan.want.Idx+1, err))
	}
	_, jumpErr := verifyJump(c, plan.want, 600*time.Millisecond)
	if err := d.restoreAction(plan, nil); err != nil {
		return fail(err)
	}
	if jumpErr != nil {
		return fail(fmt.Errorf("verify restore position #%d: %w", plan.want.Idx+1, jumpErr))
	}

	var warnings []string
	if plan.warning != "" {
		warnings = append(warnings, plan.warning)
	}
	offset := ""
	if plan.timePos > 2 {
		seekErr := d.seekRestore(c, plan)
		if isRestoreInterrupted(seekErr) {
			return fail(seekErr)
		}
		if seekErr != nil {
			warnings = append(warnings, fmt.Sprintf("seek to %s failed: %v", mmss(plan.timePos), seekErr))
		} else {
			offset = fmt.Sprintf(" (%s in)", mmss(plan.timePos))
		}
	}
	if err := d.restoreAction(plan, func() error {
		ctx, cancel := ctxTimeout(5 * time.Second)
		defer cancel()
		return restoreCall(ctx, c, "set_property", "pause", plan.paused)
	}); err != nil {
		if isRestoreInterrupted(err) {
			return fail(err)
		}
		warnings = append(warnings, fmt.Sprintf("set pause to %t failed: %v", plan.paused, err))
	}
	rep.Out = fmt.Sprintf("restored %d tracks at #%d%s%s", plan.count, plan.want.Idx+1, offset, plan.fallback)
	if len(warnings) > 0 {
		rep.Out += "\n" + strings.Join(warnings, "\n")
	}
	return rep
}

func (d *daemon) seekRestore(c restoreMPV, plan restorePlan) error {
	if _, err := waitEntryLoaded(c, plan.want, 20*time.Second); err != nil {
		if guardErr := d.restoreAction(plan, nil); guardErr != nil {
			return guardErr
		}
		return err
	}
	return d.restoreAction(plan, func() error {
		ctx, cancel := ctxTimeout(5 * time.Second)
		defer cancel()
		loaded, err := restoreEntryLoaded(ctx, c, plan.want)
		if err != nil {
			return err
		}
		if !loaded {
			return errJumpTargetMoved
		}
		return restoreCall(ctx, c, "set_property", "time-pos", plan.timePos)
	})
}

func restoreCall(ctx context.Context, c restoreMPV, args ...any) error {
	_, status, err := c.Call(ctx, args...)
	if err != nil {
		return err
	}
	switch status {
	case "success":
		return nil
	case "":
		return errors.New("mpv returned no command status")
	default:
		return errors.New(status)
	}
}

// snapshot persists the live mpv queue + position so a kill never loses it.
// Callers hold d.mu, so d.ipc cannot change under it.
func (d *daemon) snapshot() {
	d.snapshotWith(d.ipc)
}

// With mu held, schedule a snapshot. The snapshot takes the same lock so it
// never sees an intermediate playlist during a multi-command mutation.
func (d *daemon) snapshotLater() {
	if d.snapQueued {
		return
	}
	d.snapQueued = true
	go func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.snapQueued = false
		d.snapshot()
	}()
}

// snapshotWith persists the queue for a known client without taking d.mu.
func (d *daemon) snapshotWith(c *ipcClient) {
	if c == nil {
		return
	}
	select {
	case <-c.closed:
		return
	default:
	}
	d.persistSnapshot(c, false, "")
}

func (d *daemon) persistSnapshot(c *ipcClient, allowEmpty bool, autosavePath string) error {
	path, logPath := stateFile(), daemonLogPath()
	// An ordinary snapshot can wait for the next tick if a read is in flight.
	// An explicit empty start or a final save before quit must get its own read.
	regular := !allowEmpty
	var started time.Time
	if regular {
		if !d.snapMu.TryLock() {
			return nil
		}
		if d.snapFlight {
			d.snapMu.Unlock()
			return nil
		}
		d.snapFlight = true
		started = time.Now()
		d.snapMu.Unlock()
	}

	r, err := d.readSnapshot(c, allowEmpty)

	d.snapMu.Lock()
	if regular {
		d.snapFlight = false
		if d.lastSnapAt.After(started) {
			// A start or stop completed while this older read was in flight.
			d.snapMu.Unlock()
			return nil
		}
	}
	if err == nil {
		err = d.commitSnapshot(c, r, path, autosavePath)
	}
	d.lastSnapAt, d.lastSnapErr = time.Now(), err
	d.snapMu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "snapshot (%s): %v\n", logPath, err)
	}
	return err
}

func (d *daemon) readSnapshot(c *ipcClient, allowEmpty bool) (snapRead, error) {
	r := snapRead{AllowEmpty: allowEmpty}
	pl, err := d.playlist(c)
	if err != nil {
		return r, fmt.Errorf("read playlist: %w", err)
	}
	r.Pos, err = snapshotProperty[int](c, "playlist-pos", 3*time.Second)
	r.PosOK = err == nil
	if err != nil {
		return r, err
	}
	r.Paused, err = snapshotProperty[bool](c, "pause", 3*time.Second)
	r.PausedOK = err == nil
	r.TimePos, err = snapshotProperty[float64](c, "time-pos", 2*time.Second)
	r.TimePosOK = err == nil
	r.Tracks = make([]Track, 0, len(pl))
	for _, e := range pl {
		r.Tracks = append(r.Tracks, Track{URL: e.Filename, Title: d.titleOf(e)})
	}
	return r, nil
}

// snapshotProperty requires a value. Decoding a JSON null into a scalar
// directly would silently turn a missing property into a zero value.
func snapshotProperty[T int | bool | float64](c *ipcClient, name string, timeout time.Duration) (T, error) {
	ctx, cancel := ctxTimeout(timeout)
	defer cancel()
	value, err := readProperty[T](ctx, c, name)
	if err != nil {
		return value, fmt.Errorf("read %s: %w", name, err)
	}
	return value, nil
}

// commitSnapshot runs with snapMu held and no IPC calls.
func (d *daemon) commitSnapshot(c *ipcClient, r snapRead, path, autosavePath string) error {
	select {
	case <-c.closed:
		return errConnClosed
	default:
	}
	if d.lastGood == nil {
		// A restarted daemon still has a recovery state to protect.
		if prev, err := loadSnapshot(path); err == nil {
			d.lastGood = &prev
		}
	}
	s, err := mergePartial(d.lastGood, r)
	if err != nil {
		return err
	}
	if autosavePath != "" {
		if err := writeM3U(autosavePath, s.Tracks); err != nil {
			return fmt.Errorf("save autosave playlist: %w", err)
		}
	}
	if err := saveSnapshot(path, s); err != nil {
		return fmt.Errorf("save snapshot: %w", err)
	}
	d.lastGood = &s
	return nil
}

func (d *daemon) snapshotStatus() string {
	d.snapMu.Lock()
	at, err := d.lastSnapAt, d.lastSnapErr
	d.snapMu.Unlock()
	if at.IsZero() {
		return "last snapshot: no attempts yet"
	}
	age := time.Since(at).Truncate(time.Second)
	if err != nil {
		return fmt.Sprintf("last snapshot: %s ago (FAILED: %v)", age, err)
	}
	return fmt.Sprintf("last snapshot: %s ago (ok)", age)
}

// playlist-pos can change before playback switches. Check the playing index
// and its filename before relying on duration from the demuxer.
func restoreEntryLoaded(ctx context.Context, c mpvView, want jumpTarget) (bool, error) {
	pl, err := readPlaylist(ctx, c)
	if err != nil {
		return false, fmt.Errorf("read playlist: %w", err)
	}
	if want.Idx < 0 || want.Idx >= len(pl) || pl[want.Idx].Filename != want.File {
		return false, nil
	}
	pos, err := jumpPosition(ctx, c)
	if err != nil {
		return false, fmt.Errorf("read playlist-pos: %w", err)
	}
	if pos != want.Idx {
		return false, nil
	}
	playing, err := c.PropInt(ctx, "playlist-playing-pos")
	if err != nil {
		return false, fmt.Errorf("read playlist-playing-pos: %w", err)
	}
	if playing != want.Idx {
		return false, nil
	}
	dur, err := c.PropFloat(ctx, "duration")
	if err != nil {
		// mpv reports this while the current entry's demuxer is opening.
		if err.Error() == "property unavailable" {
			return false, nil
		}
		return false, fmt.Errorf("read duration: %w", err)
	}
	return dur > 0, nil
}

func waitEntryLoaded(c mpvView, want jumpTarget, budget time.Duration) (bool, error) {
	return pollRestore(budget, func(ctx context.Context) (bool, error) {
		return restoreEntryLoaded(ctx, c, want)
	})
}

func pollRestore(budget time.Duration, ready func(context.Context) (bool, error)) (bool, error) {
	ctx, cancel := ctxTimeout(budget)
	defer cancel()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if ok, err := ready(ctx); err != nil || ok {
			return ok, err
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return false, ctx.Err()
}

// ---------- server ----------

func (d *daemon) Run() error {
	if err := os.MkdirAll(filepath.Dir(d.ctl), 0o755); err != nil {
		return err
	}
	// A live daemon answers ping; a dead one leaves a stale socket file behind.
	if out, err := controlCall(d.ctl, "ping", nil, 1500*time.Millisecond); err == nil && out == "pong" {
		return errDaemonRunning
	}
	os.Remove(d.ctl)
	ln, err := net.Listen("unix", d.ctl)
	if err != nil {
		return err
	}
	defer ln.Close()

	go d.eventLoop()
	go d.autosaveLoop()

	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go func(c net.Conn) {
			defer c.Close()
			dec := json.NewDecoder(c)
			enc := json.NewEncoder(c)
			for {
				var req ctlRequest
				if err := dec.Decode(&req); err != nil {
					return
				}
				// subprocess-backed verbs resolve here, outside the mutex
				req, early := d.resolveOutsideMu(req)
				var rep ctlReply
				if early != nil {
					rep = *early
				} else {
					var after func(ctlReply) ctlReply
					d.mu.Lock()
					rep, after = d.handle(req)
					d.mu.Unlock()
					// Teardown, position verification, and restore waits
					// finish here so the daemon lock is free while they sleep.
					if after != nil {
						rep = after(rep)
					}
				}
				if err := enc.Encode(rep); err != nil {
					return
				}
			}
		}(conn)
	}
}

// eventLoop drains mpv property events (keeps the lossy channel empty; the
// autosave loop is what actually persists state).
func (d *daemon) eventLoop() {
	for {
		d.mu.Lock()
		c := d.ipc
		d.mu.Unlock()
		if c == nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		select {
		case <-c.Events:
		case <-c.closed:
			time.Sleep(200 * time.Millisecond)
		}
	}
}

// autosaveLoop snapshots every 10s while mpv is alive — crash-safe, no cron.
func (d *daemon) autosaveLoop() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for range t.C {
		d.mu.Lock()
		d.snapshot()
		d.mu.Unlock()
	}
}

func runDaemon() error {
	d := &daemon{sock: mpvSock(), ctl: ctlSock(),
		titles: newTitleCache(filepath.Join(homeDir(), ".dj", "titles.json")),
		bans:   newBanList(filepath.Join(homeDir(), ".dj", "bans.json"))}
	if err := d.Run(); err != nil {
		return err
	}
	return nil
}
