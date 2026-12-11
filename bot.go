package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type tgClient struct {
	token string
	base  string
	http  *http.Client

	callbackMu      sync.Mutex
	seenCallbacks   map[string]time.Time
	lastSeenSweep   time.Time
	pendingConfirms map[confirmMessage]pendingConfirm
}

type tgUpdate struct {
	UpdateID      int              `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgMessage struct {
	MessageID int `json:"message_id"`
	Chat      struct {
		ID int64 `json:"id"`
	} `json:"chat"`
	Text string `json:"text"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	Data    string     `json:"data"`
	Message *tgMessage `json:"message"`
}

func newTG(token string) *tgClient {
	return &tgClient{
		token: token,
		base:  "https://api.telegram.org/bot" + token + "/",
		http:  &http.Client{Timeout: 70 * time.Second},
	}
}

func (t *tgClient) call(method string, params map[string]any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest("POST", t.base+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var env struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	if !env.OK {
		// keep the HTTP status in the text: it is what tells a 409 Conflict
		// (another getUpdates poller owns the token) apart from a transient blip
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%s (http %d)", env.Description, resp.StatusCode)
		}
		return nil, errors.New(env.Description)
	}
	return env.Result, nil
}

// ---- env / allowlist ----

func readEnvFile(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

func allowedChats() map[string]bool {
	allow := map[string]bool{}
	dir := filepath.Join(homeDir(), ".hermes", "channel_directory.json")
	if buf, err := os.ReadFile(dir); err == nil {
		var d struct {
			Platforms struct {
				Telegram []struct {
					ID string `json:"id"`
				} `json:"telegram"`
			} `json:"platforms"`
		}
		if json.Unmarshal(buf, &d) == nil {
			for _, c := range d.Platforms.Telegram {
				if c.ID != "" {
					allow[c.ID] = true
				}
			}
		}
	}
	if v := os.Getenv("DJ_TG_CHAT"); v != "" {
		allow[v] = true
	}
	return allow
}

// ---- menu / text ----

func kbMenu() map[string]any {
	btn := func(text, data string) map[string]any {
		return map[string]any{"text": text, "callback_data": data}
	}
	return map[string]any{"inline_keyboard": [][]map[string]any{
		{btn("🔄 Now", "now"), btn("📜 Queue", "list")},
		{btn("⏭ Skip", "skip"), btn("⏸ Pause", "pause"), btn("▶️ Play", "play")},
		{btn("💾 Save", "save"), btn("🛑 Stop mpv…", "stop")},
		{btn("↩️ Restore…", "restore")},
		{btn("🔉 Vol -10", "vol:-10"), btn("🔊 Vol +10", "vol:+10")},
	}}
}

const botHelp = `🎧 DJ bot
/now — what's playing
/list — queue
/add <song or url> — queue it
/find <words> — search, then tap a hit to queue
/rm <n> — drop track n
/pos <n> — jump to n
/skip /pause /play
/vol — show volume, /vol 40 | /vol +10 | /vol -10
/save — dump queue to m3u
/restore — bring back the saved queue
/ban <n|words> — never queue this again (drops it now)
/bans — show the ban list
/unban <n> — lift a ban
/startmpv [m3u] — launch mpv
/stop — kill mpv
/status — mpv alive?`

var botCommands = [][2]string{
	{"now", "what's playing"}, {"list", "show the queue"}, {"add", "queue a song or url"},
	{"find", "search youtube, tap to queue"},
	{"rm", "remove track by number"}, {"pos", "jump to a track"}, {"skip", "skip current"},
	{"pause", "pause"}, {"play", "resume"}, {"vol", "volume 0-100 or +10 / -10"},
	{"save", "save queue to m3u"}, {"restore", "restore the saved queue"},
	{"ban", "never queue a track again"}, {"bans", "show the ban list"}, {"unban", "lift a ban by number"},
	{"startmpv", "launch mpv"}, {"stop", "stop mpv"}, {"status", "is mpv alive"},
	{"help", "commands"},
}

// callCtl is the bot's only way to act: it is just another control client.
func callCtl(cmd string, args []string, timeout time.Duration) string {
	sock, err := ensureDaemon()
	if err != nil {
		return "⚠️ " + err.Error()
	}
	out, err := controlCall(sock, cmd, args, timeout)
	if err != nil {
		if out != "" {
			return out + "\n⚠️ " + err.Error()
		}
		return "⚠️ " + err.Error()
	}
	return out
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// validVideoID gates youtube ids that arrive from callback_data before they are
// pasted into a URL: 11 chars, base64url alphabet only.
func botVideoID(s string) bool {
	if len(s) != 11 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
		default:
			return false
		}
	}
	return true
}

type findHit struct {
	id    string
	title string
}

// parseFindHits reads the search verb's "<n>\t<11-char-id>\t<title>" lines.
func parseFindHits(s string) []findHit {
	var hits []findHit
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 3 {
			continue
		}
		id := strings.TrimSpace(f[1])
		if !botVideoID(id) {
			continue
		}
		title := strings.TrimSpace(strings.Join(f[2:], " "))
		if title == "" {
			title = id
		}
		hits = append(hits, findHit{id: id, title: title})
	}
	return hits
}

// findReply turns a search reply into a numbered list plus one tap target per
// hit. Nothing is queued here — the tap does that.
func findReply(out string) (string, any) {
	hits := parseFindHits(out)
	if len(hits) == 0 {
		return out, nil
	}
	var b strings.Builder
	b.WriteString("🔎 results — tap one to queue:\n")
	row := make([]map[string]any, 0, len(hits))
	for i, h := range hits {
		fmt.Fprintf(&b, "%d. %s\n", i+1, clipRunes(h.title, 70))
		row = append(row, map[string]any{
			"text":          strconv.Itoa(i + 1),
			"callback_data": "q:" + h.id, // 13 bytes, well under Telegram's 64
		})
	}
	return b.String(), map[string]any{"inline_keyboard": [][]map[string]any{row}}
}

var botCtl = callCtl

// handleBotCommand returns the reply text and an optional keyboard; a nil
// keyboard means "use the main menu".
func handleBotCommand(text string) (string, any) {
	parts := strings.Fields(text)
	if len(parts) == 0 {
		return botHelp, nil
	}
	cmd := parts[0]
	if i := strings.Index(cmd, "@"); i > 0 {
		cmd = cmd[:i]
	}
	cmd = strings.ToLower(cmd)
	args := parts[1:]
	switch cmd {
	case "/start", "/help", "/menu":
		return botHelp, nil
	case "/now":
		return botCtl("now", nil, 10*time.Second), nil
	case "/list", "/ls":
		return botCtl("list", nil, 15*time.Second), nil
	case "/add":
		if len(args) == 0 {
			return "usage: /add <song name or youtube url>", nil
		}
		// the daemon answers "queued: <title>" — pass it through verbatim
		return botCtl("add", args, 180*time.Second), nil
	case "/find", "/search":
		if len(args) == 0 {
			return "usage: /find <words>", nil
		}
		return findReply(botCtl("search", args, 55*time.Second)) // > daemon's 45s ytSearch ctx
	case "/rm":
		if len(args) == 0 {
			return "usage: /rm <n>", nil
		}
		return botCtl("rm", args[:1], 15*time.Second), nil
	case "/pos":
		if len(args) == 0 {
			return "usage: /pos <n>", nil
		}
		return botCtl("pos", args[:1], 15*time.Second), nil
	case "/skip":
		// the daemon's skip reply already re-reads media-title: asking for
		// "now" here raced the freshly loading track
		return botCtl("skip", nil, 15*time.Second), nil
	case "/pause":
		return botCtl("pause", nil, 10*time.Second), nil
	case "/play":
		return botCtl("play", nil, 10*time.Second), nil
	case "/vol", "/volume":
		if len(args) == 0 {
			return botCtl("vol", nil, 10*time.Second), nil
		}
		return botCtl("vol", args[:1], 10*time.Second), nil
	case "/save":
		return botCtl("save", nil, 30*time.Second), nil
	case "/restore":
		return botCtl("restore", nil, 90*time.Second), nil
	case "/ban":
		if len(args) == 0 {
			return "usage: /ban <n> to ban a queue track, or /ban <Dior> to ban by name", nil
		}
		return botCtl("ban", args, 90*time.Second), nil
	case "/bans":
		return botCtl("bans", nil, 10*time.Second), nil
	case "/unban":
		if len(args) == 0 {
			return "usage: /unban <n>   (n from /bans)", nil
		}
		return botCtl("unban", args[:1], 10*time.Second), nil
	case "/startmpv":
		return botCtl("start", args, 60*time.Second), nil
	case "/stop", "/kill":
		return botCtl("stop", nil, 30*time.Second), nil
	case "/status":
		return botCtl("status", nil, 10*time.Second), nil
	}
	// bare chat text must never hit yt-dlp: a stray sentence once queued a song
	return "⚠️ not a command — nothing queued.\nUse /add <song or url> to queue music, /help for the list.", nil
}

// ---- sending ----

func chunkText(s string, max int) []string {
	if max <= 0 {
		return []string{s}
	}
	var parts []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			parts = append(parts, cur.String())
			cur.Reset()
		}
	}
	for _, line := range strings.SplitAfter(s, "\n") {
		if len(line) > max {
			// a single oversized line cannot be split on line boundaries
			flush()
			parts = append(parts, splitByRunes(line, max)...)
			continue
		}
		if cur.Len()+len(line) > max {
			flush()
		}
		cur.WriteString(line)
	}
	flush()
	if len(parts) == 0 {
		parts = []string{s}
	}
	return parts
}

// splitByRunes cuts on rune boundaries so multi-byte titles do not produce
// invalid UTF-8, and never exceeds max bytes either.
func splitByRunes(s string, max int) []string {
	var out []string
	var b strings.Builder
	for _, r := range s {
		if b.Len()+utf8.RuneLen(r) > max {
			out = append(out, b.String())
			b.Reset()
		}
		b.WriteRune(r)
	}
	if b.Len() > 0 {
		out = append(out, b.String())
	}
	return out
}

func (t *tgClient) sendLong(chatID int64, text string, markup any) {
	parts := chunkText(text, 3800)
	for i, p := range parts {
		params := map[string]any{"chat_id": chatID, "text": p}
		if markup != nil && i == len(parts)-1 {
			params["reply_markup"] = markup
		}
		if _, err := t.call("sendMessage", params); err != nil {
			fmt.Fprintf(os.Stderr, "djbot: sendMessage: %v (retrying once)\n", err)
			time.Sleep(2 * time.Second)
			if _, err2 := t.call("sendMessage", params); err2 != nil {
				fmt.Fprintf(os.Stderr, "djbot: sendMessage retry failed: %v\n", err2)
			}
		}
	}
}

// ---- polling ----

var botOffsetPath = filepath.Join(homeDir(), ".dj", "bot.offset")

func offsetPath() string { return botOffsetPath }

func readOffsetOrFail() (int, error) {
	buf, err := os.ReadFile(offsetPath())
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read bot.offset: %w", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(buf)))
	if err != nil || n < 0 {
		return 0, errors.New("bot.offset is corrupt — delete it or fix it before starting (refusing to replay 24h of commands)")
	}
	return n, nil
}

func writeOffset(n int) error {
	path := offsetPath()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".offset-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(strconv.Itoa(n))
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func botStartedPath() string { return filepath.Join(homeDir(), ".dj", "bot.started") }

func readStarted() (time.Time, bool) {
	buf, err := os.ReadFile(botStartedPath())
	if err != nil {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(buf)), 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

func writeStarted(at time.Time) {
	_ = os.MkdirAll(filepath.Dir(botStartedPath()), 0o755)
	_ = os.WriteFile(botStartedPath(), []byte(strconv.FormatInt(at.Unix(), 10)), 0o644)
}

func runBot() error {
	off, err := readOffsetOrFail()
	if err != nil {
		return err
	}
	env := readEnvFile(filepath.Join(homeDir(), ".hermes", ".env"))
	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		token = env["TELEGRAM_BOT_TOKEN"]
	}
	if token == "" {
		return errors.New("no TELEGRAM_BOT_TOKEN in ~/.hermes/.env")
	}
	t := newTG(token)

	meRaw, err := t.call("getMe", nil)
	if err != nil {
		return fmt.Errorf("getMe: %w", err)
	}
	var me struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
	}
	_ = json.Unmarshal(meRaw, &me)

	cmds := make([]map[string]any, 0, len(botCommands))
	for _, c := range botCommands {
		cmds = append(cmds, map[string]any{"command": c[0], "description": c[1]})
	}
	if _, err := t.call("setMyCommands", map[string]any{"commands": cmds}); err != nil {
		fmt.Fprintf(os.Stderr, "djbot: setMyCommands: %v\n", err)
	}

	allow := allowedChats()
	delete(allow, fmt.Sprintf("%d", me.ID)) // a bot cannot message itself
	// fail closed: an empty allowlist would hand mpv to every stranger who
	// finds the bot, so refuse to poll at all
	if len(allow) == 0 {
		return errors.New("refusing to start: telegram allowlist is empty (no telegram ids in ~/.hermes/channel_directory.json and DJ_TG_CHAT unset)")
	}
	fmt.Fprintf(os.Stderr, "djbot: poll as @%s | allowed chats: %v\n", me.Username, keysOf(allow))

	now := time.Now()
	if last, ok := readStarted(); !ok || now.Sub(last) > 30*time.Minute {
		for id := range allow {
			var cid int64
			fmt.Sscanf(id, "%d", &cid)
			t.sendLong(cid, "🎧 DJ bot online — buttons below, /help for commands", kbMenu())
		}
	}
	writeStarted(now)
	return t.pollUpdates(allow, off)
}

type chatLane struct {
	mu   sync.Mutex
	tail chan struct{}
}

type dispatchedUpdate struct {
	offset   int
	finished bool
}

type botDispatcher struct {
	client *tgClient
	allow  map[string]bool
	sem    chan struct{}

	mu      sync.Mutex
	lanes   map[int64]*chatLane
	pending []*dispatchedUpdate
	offset  int
	err     error
}

func newBotDispatcher(client *tgClient, allow map[string]bool, offset int) *botDispatcher {
	return &botDispatcher{
		client: client, allow: allow, sem: make(chan struct{}, 4),
		lanes: make(map[int64]*chatLane), offset: offset,
	}
}

// laneFor is called while holding d.mu.
func (d *botDispatcher) laneFor(id int64) *chatLane {
	lane := d.lanes[id]
	if lane == nil {
		lane = &chatLane{}
		d.lanes[id] = lane
	}
	return lane
}

// dispatch registers updates in delivery order before starting any goroutine.
func (d *botDispatcher) dispatch(u tgUpdate) <-chan struct{} {
	m := u.Message
	if u.CallbackQuery != nil {
		m = u.CallbackQuery.Message
	}
	var chatID int64
	if m != nil {
		chatID = m.Chat.ID
	}
	update := &dispatchedUpdate{offset: u.UpdateID + 1}
	done := make(chan struct{})
	d.mu.Lock()
	lane := d.laneFor(chatID)
	previous := lane.tail
	lane.tail = done
	d.pending = append(d.pending, update)
	d.mu.Unlock()

	go func() {
		defer func() {
			d.mu.Lock()
			if r := recover(); r != nil && d.err == nil {
				d.err = fmt.Errorf("bot handler panicked on update %d: %v", u.UpdateID, r)
			}
			if lane.tail == done {
				delete(d.lanes, chatID)
			}
			d.mu.Unlock()
			close(done)
		}()
		// A mutex alone would let goroutine scheduling choose the order. Wait
		// for our predecessor before taking one of the cross-chat slots.
		if previous != nil {
			<-previous
		}
		d.sem <- struct{}{}
		defer func() { <-d.sem }()
		if _, err := d.checkpoint(); err != nil {
			return
		}
		lane.mu.Lock()
		defer lane.mu.Unlock()
		d.client.handleUpdate(u, d.allow)
		d.persistOffset(update)
	}()
	return done
}

func (d *botDispatcher) checkpoint() (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.offset, d.err
}

func (d *botDispatcher) persistOffset(update *dispatchedUpdate) {
	d.mu.Lock()
	defer d.mu.Unlock()
	update.finished = true
	ready := 0
	for ready < len(d.pending) && d.pending[ready].finished {
		ready++
	}
	if ready == 0 || d.err != nil {
		return
	}
	// Telegram treats an offset as cumulative, so a later completion cannot
	// skip an earlier unfinished update. A crash can replay a handler that
	// already ran, giving reads and explicit commands at-least-once delivery.
	offset := d.pending[ready-1].offset
	if err := writeOffset(offset); err != nil {
		d.err = fmt.Errorf("persist bot.offset: %w", err)
		return
	}
	d.offset = offset
	clear(d.pending[:ready])
	d.pending = d.pending[ready:]
}

func (t *tgClient) handleUpdate(u tgUpdate, allow map[string]bool) {
	if u.CallbackQuery != nil {
		t.handleCallback(u.CallbackQuery, allow)
		return
	}
	m := u.Message
	if m == nil {
		return
	}
	if !allow[strconv.FormatInt(m.Chat.ID, 10)] {
		fmt.Fprintf(os.Stderr, "djbot: ignored message from unlisted chat %d\n", m.Chat.ID)
		return
	}
	if strings.TrimSpace(m.Text) == "" {
		return
	}
	msg, markup := handleBotCommand(m.Text)
	if markup == nil {
		markup = kbMenu()
	}
	t.sendLong(m.Chat.ID, msg, markup)
}

func (t *tgClient) pollUpdates(allow map[string]bool, off int) error {
	d := newBotDispatcher(t, allow, off)
	const baseBackoff = 2 * time.Second
	const maxBackoff = 30 * time.Second
	backoff := baseBackoff
	for {
		ack, err := d.checkpoint()
		if err != nil {
			return err
		}
		// Polling past an update acknowledges it on Telegram's side too.
		params := map[string]any{"offset": ack, "timeout": 30}
		res, err := t.call("getUpdates", params)
		if err != nil {
			msg := err.Error()
			if strings.Contains(msg, "Conflict") || strings.Contains(msg, "409") {
				// another getUpdates poller owns this token (e.g. a Hermes
				// gateway): two pollers just steal each other's updates
				fmt.Fprintf(os.Stderr, "djbot: another bot process is polling this token (409 Conflict) — exiting instead of fighting: %v\n", err)
				return fmt.Errorf("getUpdates conflict: %w", err)
			}
			fmt.Fprintf(os.Stderr, "djbot: poll error (retry in %s): %v\n", backoff, err)
			time.Sleep(backoff)
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue
		}
		backoff = baseBackoff
		var ups []tgUpdate
		if err := json.Unmarshal(res, &ups); err != nil {
			continue
		}
		sort.Slice(ups, func(i, j int) bool { return ups[i].UpdateID < ups[j].UpdateID })
		before := off
		for _, u := range ups {
			if u.UpdateID < off {
				continue
			}
			off = u.UpdateID + 1
			d.dispatch(u)
		}
		if len(ups) > 0 && off == before {
			// Telegram immediately returns outstanding updates, up to 100.
			// Give their handlers time to finish before requesting them again.
			time.Sleep(250 * time.Millisecond)
		}
	}
}

const callbackTTL = 60 * time.Second

type confirmMessage struct {
	chatID    int64
	messageID int
}

type pendingConfirm struct {
	verb   string
	opened time.Time
}

func (c pendingConfirm) data() string {
	return fmt.Sprintf("cfm:%s:%d", c.verb, c.opened.Unix())
}

var confirmPrompts = map[string]string{
	"stop":    "Stop mpv?",
	"restore": "Replace the current queue with the saved queue?",
}

func cfmMarkup(c pendingConfirm) map[string]any {
	return map[string]any{"inline_keyboard": [][]map[string]any{{
		{"text": "Confirm", "callback_data": c.data()},
		{"text": "Cancel", "callback_data": "cfm:no"},
	}}}
}

func (t *tgClient) rememberCallback(id string, now time.Time) bool {
	t.callbackMu.Lock()
	defer t.callbackMu.Unlock()
	if now.Sub(t.lastSeenSweep) >= callbackTTL {
		for id, seen := range t.seenCallbacks {
			if now.Sub(seen) > callbackTTL {
				delete(t.seenCallbacks, id)
			}
		}
		for key, pending := range t.pendingConfirms {
			if now.Sub(pending.opened) > callbackTTL {
				delete(t.pendingConfirms, key)
			}
		}
		t.lastSeenSweep = now
	}
	if seen, ok := t.seenCallbacks[id]; ok && now.Sub(seen) <= callbackTTL {
		return false
	}
	if t.seenCallbacks == nil {
		t.seenCallbacks = make(map[string]time.Time)
	}
	t.seenCallbacks[id] = now
	return true
}

func (t *tgClient) answerCallback(id, text string) {
	_, _ = t.call("answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text})
}

func (t *tgClient) requestConfirmation(cq *tgCallbackQuery, key confirmMessage, prompt string) {
	t.answerCallback(cq.ID, "Confirm to continue")
	t.callbackMu.Lock()
	if t.pendingConfirms == nil {
		t.pendingConfirms = make(map[confirmMessage]pendingConfirm)
	}
	confirmation, ok := t.pendingConfirms[key]
	now := time.Now()
	if !ok || confirmation.verb != cq.Data || now.Sub(confirmation.opened) > callbackTTL {
		confirmation = pendingConfirm{verb: cq.Data, opened: now}
		t.pendingConfirms[key] = confirmation
	}
	t.callbackMu.Unlock()
	if err := t.editText(key.chatID, key.messageID, prompt, cfmMarkup(confirmation)); err != nil {
		fmt.Fprintf(os.Stderr, "djbot: edit confirmation: %v\n", err)
	}
}

func (t *tgClient) confirmCallback(cq *tgCallbackQuery, key confirmMessage) string {
	cancel := cq.Data == "cfm:no"
	t.callbackMu.Lock()
	confirmation, ok := t.pendingConfirms[key]
	matches := ok && (cancel || cq.Data == confirmation.data())
	if matches {
		delete(t.pendingConfirms, key)
	}
	t.callbackMu.Unlock()

	if matches && time.Since(confirmation.opened) <= callbackTTL {
		if !cancel {
			return confirmation.verb
		}
		t.answerCallback(cq.ID, "Cancelled")
		t.callbackReply(key, botHelp)
		return ""
	}
	t.answerCallback(cq.ID, "expired, tap again")
	// A sweep or restart can remove the pending state while the old buttons
	// remain visible. Restore the menu on that message so the user can retry.
	if matches || !ok && (cq.Message.Text == confirmPrompts["stop"] || cq.Message.Text == confirmPrompts["restore"]) {
		t.callbackReply(key, botHelp)
	}
	return ""
}

func (t *tgClient) handleCallback(cq *tgCallbackQuery, allow map[string]bool) {
	if !t.rememberCallback(cq.ID, time.Now()) {
		return
	}
	if cq.Message == nil {
		// answer anyway: an untouched callback query leaves the tap spinner up
		t.answerCallback(cq.ID, "expired")
		return
	}
	chatID := cq.Message.Chat.ID
	if !allow[strconv.FormatInt(chatID, 10)] {
		t.answerCallback(cq.ID, "not allowed")
		return
	}
	key := confirmMessage{chatID: chatID, messageID: cq.Message.MessageID}

	// a /find hit: q:<11-char video id>
	if id, ok := strings.CutPrefix(cq.Data, "q:"); ok {
		if !botVideoID(id) {
			t.answerCallback(cq.ID, "unknown")
			return
		}
		t.answerCallback(cq.ID, "queueing…")
		out := botCtl("add", []string{"https://www.youtube.com/watch?v=" + id}, 180*time.Second)
		t.callbackReply(key, out)
		return
	}

	// a volume button: vol:-10 / vol:+10
	if arg, ok := strings.CutPrefix(cq.Data, "vol:"); ok {
		t.answerCallback(cq.ID, "volume")
		var vargs []string
		if arg != "" {
			vargs = []string{arg}
		}
		t.callbackReply(key, botCtl("vol", vargs, 10*time.Second))
		return
	}

	if prompt, ok := confirmPrompts[cq.Data]; ok {
		t.requestConfirmation(cq, key, prompt)
		return
	}
	verb := cq.Data
	if strings.HasPrefix(verb, "cfm:") {
		verb = t.confirmCallback(cq, key)
		if verb == "" {
			return
		}
	}
	toast, ok := map[string]string{"skip": "skipping", "pause": "pausing", "play": "playing",
		"save": "saving", "stop": "stopping mpv", "list": "loading queue…", "now": "…",
		"restore": "restoring…"}[verb]
	if !ok {
		t.answerCallback(cq.ID, "unknown")
		return
	}

	// ack the tap first: the toast lands instantly while the work runs
	t.answerCallback(cq.ID, toast)

	timeout := 30 * time.Second
	if verb == "restore" {
		timeout = 90 * time.Second
	}
	t.callbackReply(key, botCtl(verb, nil, timeout))
}

func (t *tgClient) callbackReply(key confirmMessage, text string) {
	markup := kbMenu()
	if err := t.editText(key.chatID, key.messageID, text, markup); err != nil {
		t.sendLong(key.chatID, text, markup)
	}
}

func (t *tgClient) editText(chatID int64, msgID int, text string, markup any) error {
	if len(text) > 3900 {
		return errors.New("too long to edit")
	}
	_, err := t.call("editMessageText", map[string]any{
		"chat_id": chatID, "message_id": msgID, "text": text, "reply_markup": markup,
	})
	if err != nil && strings.Contains(err.Error(), "not modified") {
		return nil // Telegram 400s when the text is identical; harmless
	}
	return err
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
