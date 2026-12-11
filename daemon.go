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
	Filename string `json:"filename"`
	Title    string `json:"title"`
}

type daemon struct {
	sock   string
	ctl    string
	mu     sync.Mutex // one command at a time => single writer to mpv
	ipc    *ipcClient
	titles *titleCache
	bans   *banList

	// Commands acquire lifeMu after mu. A continuation may take lifeMu,
	// but must never acquire mu. Generation changes require both locks.
	lifeMu  sync.Mutex
	gen     uint64
	ipcGen  uint64
	instPid int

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
	err = json.Unmarshal(raw, &pl)
	return pl, err
}

func (d *daemon) pos(c *ipcClient) (int, error) {
	ctx, cancel := ctxTimeout(3 * time.Second)
	defer cancel()
	return c.PropInt(ctx, "playlist-pos")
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
	// Run executes socket teardown and jump verification after releasing mu.
	// Only teardown needs lifeMu, to serialize socket cleanup with start.
	switch req.Cmd {
	case "stop":
		rep, after := d.stopBegin(req.ID)
		return rep, after
	case "pos":
		if len(req.Args) == 0 {
			return ctlReply{ID: req.ID, Err: "usage: dj pos <n>"}, nil
		}
		rep, after := d.jumpBegin(req.ID, req.Args[0])
		return rep, after
	}
	out, err := d.dispatch(req.Cmd, req.Args)
	rep := ctlReply{ID: req.ID, Out: out}
	if err != nil {
		rep.Err = err.Error()
	}
	return rep, nil
}

func (d *daemon) dispatch(cmd string, args []string) (string, error) {
	switch cmd {
	case "ping":
		return "pong", nil
	case "status":
		return d.status()
	case "now":
		return d.now()
	case "list":
		return d.list()
	case "add":
		if len(args) == 0 {
			return "", errors.New("usage: dj add <url|search words...>")
		}
		return d.add(strings.Join(args, " "))
	case "search":
		// Run() serves search outside d.mu; this keeps the verb contract in one place.
		return d.search(args)
	case "vol":
		return d.volume(args)
	case "rm":
		if len(args) == 0 {
			return "", errors.New("usage: dj rm <n>   (n = number from dj list)")
		}
		return d.remove(args[0])
	case "pos":
		if len(args) == 0 {
			return "", errors.New("usage: dj pos <n>")
		}
		return d.jump(args[0])
	case "skip":
		return d.skip()
	case "pause":
		return d.setPause(true)
	case "play":
		return d.setPause(false)
	case "save":
		path := ""
		if len(args) > 0 {
			path = args[0]
		}
		return d.save(path)
	case "start":
		pl := ""
		if len(args) > 0 {
			pl = args[0]
		}
		return d.start(pl)
	case "stop":
		return d.stop()
	case "restore":
		return d.restore()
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

func (d *daemon) now() (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	// fetch pos once and reuse it on the fallback path: an extra round trip
	// here is directly visible in `dj now` latency.
	pos, posErr := c.PropInt(ctx, "playlist-pos")
	title, err := c.PropString(ctx, "media-title")
	if err != nil || title == "" || title == "unknown" || strings.HasPrefix(title, "watch?v=") {
		pl, _ := d.playlist(c)
		if posErr == nil && pos >= 0 && pos < len(pl) {
			if t := d.titleOf(pl[pos]); t != "" {
				title = t
			} else {
				title = "(unknown) " + pl[pos].Filename
			}
		}
	}
	if title == "" {
		title = "(unknown)"
	}
	count, _ := c.PropInt(ctx, "playlist-count")
	cur, err := c.PropFloat(ctx, "time-pos")
	if err != nil {
		cur = 0
	}
	dur, _ := c.PropFloat(ctx, "duration")
	paused, _ := c.PropBool(ctx, "pause")
	state := "PLAYING"
	if paused {
		state = "PAUSED"
	}
	return fmt.Sprintf("%s  [%d/%d]  %s/%s  %s", state, pos+1, count, mmss(cur), mmss(dur), title), nil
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
	pos, _ := d.pos(c)
	var b strings.Builder
	for i, e := range pl {
		prefix := " "
		if i == pos {
			prefix = "▶"
		}
		title := d.titleOf(e)
		if title == "" {
			title = "(loading) " + e.Filename
		}
		b.WriteString(truncRunes(prefix+" "+fmt.Sprintf("%d. ", i+1)+title, 90))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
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
	d.snapshot()
	if title != "" {
		return "queued: " + title, nil
	}
	return "queued: " + url, nil
}

func (d *daemon) remove(ns string) (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(ns), "%d", &n); err != nil || n < 1 {
		return "", errors.New("usage: dj rm <n>   (n = number from dj list)")
	}
	pl, err := d.playlist(c)
	if err != nil {
		return "", err
	}
	if n > len(pl) {
		return "", fmt.Errorf("no track #%d", n)
	}
	title := pl[n-1].Title
	if title == "" {
		title = pl[n-1].Filename
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	defer cancel()
	if _, errstr, err := c.Call(ctx, "playlist-remove", n-1); err != nil {
		return "", err
	} else if errstr != "" && errstr != "success" {
		return "", errors.New(errstr)
	}
	d.snapshot()
	return fmt.Sprintf("removed #%d: %s", n, title), nil
}

type jumpTarget struct {
	Idx   int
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
				if cur < 0 || cur >= len(pl) || pl[cur].Filename != want.File {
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

func (d *daemon) jumpBegin(id int, ns string) (ctlReply, func(ctlReply) ctlReply) {
	var n int
	if _, err := fmt.Sscanf(strings.TrimSpace(ns), "%d", &n); err != nil || n < 1 {
		return ctlReply{ID: id, Err: "usage: dj pos <n>"}, nil
	}
	c, err := d.client()
	if err != nil {
		return ctlReply{ID: id, Err: err.Error()}, nil
	}
	pl, perr := d.playlist(c)
	if perr != nil {
		return ctlReply{ID: id, Err: perr.Error()}, nil
	}
	if n > len(pl) {
		return ctlReply{ID: id, Err: fmt.Sprintf("no track #%d", n)}, nil
	}
	entry := pl[n-1]
	want := jumpTarget{Idx: n - 1, File: entry.Filename, Title: d.titleOf(entry)}
	if want.Title == "" {
		want.Title = want.File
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
	return ctlReply{ID: id}, func(rep ctlReply) ctlReply {
		// The captured connection stays bound to the original mpv instance.
		actual, err := verifyJump(c, want, 600*time.Millisecond)
		d.snapshotWith(c)
		if err == nil {
			rep.Out = fmt.Sprintf("jumped to #%d: %s", n, want.Title)
		} else if actual < 0 {
			rep.Err = fmt.Sprintf("jumped: position unavailable, expected #%d (%v)", n, err)
		} else {
			rep.Err = fmt.Sprintf("jumped: position is #%d, expected #%d (%v)", actual+1, n, err)
		}
		return rep
	}
}

func (d *daemon) jump(ns string) (string, error) {
	rep, after := d.jumpBegin(0, ns)
	if after != nil {
		rep = after(rep)
	}
	if rep.Err != "" {
		return rep.Out, errors.New(rep.Err)
	}
	return rep.Out, nil
}

func (d *daemon) skip() (string, error) {
	c, err := d.client()
	if err != nil {
		return "", err
	}
	bctx, bcancel := ctxTimeout(5 * time.Second)
	before, berr := c.PropInt(bctx, "playlist-pos")
	count, cerr := c.PropInt(bctx, "playlist-count")
	befTitle, _ := c.PropString(bctx, "media-title")
	bcancel()
	atEnd := berr == nil && cerr == nil && before >= 0 && before == count-1

	ctx, cancel := ctxTimeout(10 * time.Second)
	_, errstr, err := c.Call(ctx, "playlist-next", "weak")
	cancel()
	if err != nil || (errstr != "" && errstr != "success") {
		if atEnd { // mpv has nowhere to go: that is the end of the queue, not a failure
			go d.snapshotWith(c)
			return "skipped → (end of queue)", nil
		}
		if err != nil {
			return "", err
		}
		return "", errors.New(errstr)
	}

	// poll instead of a blind sleep: mpv switches entries in tens of ms, so
	// this returns as soon as the position moves and never waits longer than
	// ~400ms when it does not.
	moved := false
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		pctx, pcancel := ctxTimeout(time.Second)
		p, perr := c.PropInt(pctx, "playlist-pos")
		pcancel()
		if perr == nil && p >= 0 && p != before {
			moved = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !moved && atEnd {
		go d.snapshotWith(c)
		return "skipped → (end of queue)", nil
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
	if title == "" {
		if pl, perr := d.playlist(c); perr == nil {
			if p, perr := d.pos(c); perr == nil && p >= 0 && p < len(pl) {
				title = d.titleOf(pl[p])
				if title == "" {
					title = pl[p].Filename
				}
			}
		}
	}
	// persistence is not worth making the reply wait
	go d.snapshotWith(c)
	if title == "" {
		title = "(unknown)"
	}
	return "skipped → " + title, nil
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
	d.snapshot()
	if p {
		return "paused", nil
	}
	return "playing", nil
}

func (d *daemon) save(path string) (string, error) {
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
	if err := writeM3U(path, tracks); err != nil {
		return "", err
	}
	return fmt.Sprintf("saved: %s (%d tracks)", path, len(tracks)), nil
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

func (d *daemon) restore() (string, error) {
	snap, err := loadSnapshot(stateFile())
	fallback := ""
	if err != nil || len(snap.Tracks) == 0 {
		// stop() writes .autosave.m3u before quitting; when the json snapshot
		// is gone or empty that file is still a usable queue.
		auto := filepath.Join(playlistDir(), ".autosave.m3u")
		tracks, aerr := loadM3U(auto)
		if aerr != nil || len(tracks) == 0 {
			if err != nil {
				return "", fmt.Errorf("no snapshot at %s", stateFile())
			}
			return "", errors.New("snapshot is empty")
		}
		snap = Snapshot{Tracks: tracks}
		fallback = " (from .autosave.m3u)"
	}
	tmp := filepath.Join(playlistDir(), ".restore.m3u")
	if d.bans != nil {
		// a restore must never resurrect a banned track
		keep := make([]Track, 0, len(snap.Tracks))
		for _, t := range snap.Tracks {
			if d.bans.match(t.Title, t.URL) != nil {
				continue
			}
			keep = append(keep, t)
		}
		if len(keep) != len(snap.Tracks) {
			if snap.Pos >= len(keep) && len(keep) > 0 {
				snap.Pos = len(keep) - 1
			}
			snap.Tracks = keep
		}
	}
	if err := writeM3U(tmp, snap.Tracks); err != nil {
		return "", err
	}
	if !socketAlive(d.sock) {
		if _, err := d.start(tmp); err != nil {
			return "", err
		}
	} else {
		c, err := d.client()
		if err != nil {
			return "", err
		}
		ctx, cancel := ctxTimeout(20 * time.Second)
		defer cancel()
		if _, errstr, err := c.Call(ctx, "loadlist", tmp, "replace"); err != nil {
			return "", err
		} else if errstr != "" && errstr != "success" {
			return "", errors.New(errstr)
		}
	}
	c, err := d.client()
	if err != nil {
		return "", err
	}
	// the snapshot can be stale (a rm that landed after the last save): clamp
	// so mpv does not reject the position while the reply claims "#N".
	pos := snap.Pos
	if pos < 0 || pos >= len(snap.Tracks) {
		pos = 0
	}
	ctx, cancel := ctxTimeout(10 * time.Second)
	_, _, _ = c.Call(ctx, "set_property", "playlist-pos", pos)
	cancel()

	// resume mid-track: wait for the entry to demux, then seek to the saved offset
	seeked := 0.0
	if snap.TimePos > 2 {
		if waitLoaded(c, 20*time.Second) {
			sctx, scancel := ctxTimeout(5 * time.Second)
			_, errstr, err := c.Call(sctx, "set_property", "time-pos", snap.TimePos)
			scancel()
			if err == nil && (errstr == "" || errstr == "success") {
				seeked = snap.TimePos
			}
		}
	}
	if snap.Paused {
		pctx, pcancel := ctxTimeout(5 * time.Second)
		_, _, _ = c.Call(pctx, "set_property", "pause", true)
		pcancel()
	}
	go d.prefetchTitles(c)
	// persist immediately: the loadlist branch above changed mpv's queue, and
	// a crash before the next 10s autosave tick would re-restore the old one.
	go d.snapshotWith(c)
	if seeked > 0 {
		return fmt.Sprintf("restored %d tracks at #%d (%s in)%s", len(snap.Tracks), pos+1, mmss(seeked), fallback), nil
	}
	return fmt.Sprintf("restored %d tracks at #%d%s", len(snap.Tracks), pos+1, fallback), nil
}

// snapshot persists the live mpv queue + position so a kill never loses it.
// Callers hold d.mu, so d.ipc cannot change under it.
func (d *daemon) snapshot() {
	d.snapshotWith(d.ipc)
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
		err = d.commitSnapshot(c, r, autosavePath)
	}
	d.lastSnapAt, d.lastSnapErr = time.Now(), err
	d.snapMu.Unlock()
	if err != nil {
		fmt.Fprintf(os.Stderr, "snapshot (%s): %v\n", daemonLogPath(), err)
	}
	return err
}

func (d *daemon) readSnapshot(c *ipcClient, allowEmpty bool) (snapRead, error) {
	r := snapRead{AllowEmpty: allowEmpty}
	pl, err := d.playlist(c)
	if err != nil {
		return r, fmt.Errorf("read playlist: %w", err)
	}
	if pl == nil {
		return r, errors.New("playlist unavailable")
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
	var zero T
	raw, err := c.Prop(ctx, name)
	if err != nil {
		return zero, fmt.Errorf("read %s: %w", name, err)
	}
	var value *T
	if err := json.Unmarshal(raw, &value); err != nil {
		return zero, fmt.Errorf("read %s: %w", name, err)
	}
	if value == nil {
		return zero, fmt.Errorf("read %s: property unavailable", name)
	}
	return *value, nil
}

// commitSnapshot runs with snapMu held and no IPC calls.
func (d *daemon) commitSnapshot(c *ipcClient, r snapRead, autosavePath string) error {
	select {
	case <-c.closed:
		return errConnClosed
	default:
	}
	path := stateFile()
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

// waitLoaded blocks until mpv has a duration for the current entry, i.e. the
// file is demuxed far enough that seeking is meaningful.
func waitLoaded(c *ipcClient, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ctx, cancel := ctxTimeout(1500 * time.Millisecond)
		dur, err := c.PropFloat(ctx, "duration")
		cancel()
		if err == nil && dur > 0 {
			return true
		}
		time.Sleep(120 * time.Millisecond)
	}
	return false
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
					// verbs whose tail is a bounded wait (stop's socket
					// teardown, pos letting mpv move) finish it here so the
					// daemon lock is free while they sleep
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
		c := d.ipc
		d.mu.Unlock()
		d.snapshotWith(c)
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
