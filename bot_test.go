package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// B5: chunkText must never emit a part over the cap, even for one huge line.
func TestChunkTextOversizedSingleLine(t *testing.T) {
	huge := strings.Repeat("x", 10000)
	parts := chunkText(huge, 3800)
	if len(parts) < 3 {
		t.Fatalf("expected >=3 parts, got %d", len(parts))
	}
	for i, p := range parts {
		if len(p) > 3800 {
			t.Fatalf("part %d is %d bytes, over cap", i, len(p))
		}
	}
	if got := strings.Join(parts, ""); got != huge {
		t.Fatalf("byte total not preserved: %d vs %d", len(got), len(huge))
	}
}

// B5: splitting must land on rune boundaries (multibyte UTF-8 stays valid).
func TestChunkTextUTF8Safety(t *testing.T) {
	huge := strings.Repeat("\u00e9", 5000) // 2 bytes each = 10000 bytes
	for _, p := range chunkText(huge, 3800) {
		if len(p) > 3800 {
			t.Fatalf("part over cap: %d", len(p))
		}
		if !utf8.ValidString(p) {
			t.Fatalf("cut mid-rune")
		}
	}
}

// Multi-line text keeps its line structure.
func TestChunkTextNormal(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 200; i++ {
		b.WriteString("1. some track title here\n")
	}
	parts := chunkText(b.String(), 3800)
	for i, p := range parts {
		if len(p) > 3800 {
			t.Fatalf("part %d over cap: %d", i, len(p))
		}
	}
	if !strings.HasPrefix(parts[0], "1. some track") {
		t.Fatalf("first line lost")
	}
}

// B7: find hits parse into id+title with a valid id.
func TestParseFindHits(t *testing.T) {
	in := "1\tTCd6PfxOy0Y\tDaft Punk - Veridis Quo\n2\tHhZaHf8RP6g\tVeridis Quo (Video)\n"
	hits := parseFindHits(in)
	if len(hits) != 2 {
		t.Fatalf("expected 2 hits, got %d", len(hits))
	}
	if hits[0].id != "TCd6PfxOy0Y" {
		t.Fatalf("bad id %q", hits[0].id)
	}
	if !strings.Contains(hits[0].title, "Veridis") {
		t.Fatalf("bad title %q", hits[0].title)
	}
	if hits[1].id != "HhZaHf8RP6g" {
		t.Fatalf("second id wrong: %q", hits[1].id)
	}
}

// B7: garbage lines are dropped, not turned into buttons.
func TestParseFindHitsGarbage(t *testing.T) {
	hits := parseFindHits("not a hit\n\n1\tshort\tbad id\n")
	if len(hits) != 0 {
		t.Fatalf("expected 0 hits, got %d: %+v", len(hits), hits)
	}
}

func TestBotVideoID(t *testing.T) {
	if !botVideoID("UE_-obgiWm0") {
		t.Fatal("valid id rejected")
	}
	if botVideoID("UE_-obgiWm") {
		t.Fatal("short id accepted")
	}
	if botVideoID("UE_-obgiWm!") {
		t.Fatal("illegal char accepted")
	}
}

// /find uses a scratch daemon for this opt-in YouTube search.
func TestHandleBotCommandFindLive(t *testing.T) {
	if os.Getenv("DJGO_LIVE") != "1" {
		t.Skip("set DJGO_LIVE=1 to run a real search in the scratch rig")
	}
	rigEnv(t)
	liveGuard(t)
	startRig(t)
	sock := startRigDaemon(t)

	oldCtl := botCtl
	defer func() { botCtl = oldCtl }()
	// Dial the daemon this test started, with no automatic daemon startup.
	botCtl = func(cmd string, args []string, timeout time.Duration) string {
		out, err := controlCall(sock, cmd, args, timeout)
		if err != nil {
			t.Fatalf("scratch daemon %s: %v", cmd, err)
		}
		return out
	}

	txt, markup := handleBotCommand("/find daft punk veridis quo")
	kb, ok := markup.(map[string]any)
	if !ok {
		t.Fatalf("search reply %q has no inline keyboard: %#v", txt, markup)
	}
	rows, ok := kb["inline_keyboard"].([][]map[string]any)
	if !ok || len(rows) != 1 || len(rows[0]) == 0 {
		t.Fatalf("search reply %q has an invalid inline keyboard: %#v", txt, kb)
	}
	lines := strings.Split(strings.TrimSpace(txt), "\n")
	if len(lines) != len(rows[0])+1 {
		t.Fatalf("search reply %q does not match its %d buttons", txt, len(rows[0]))
	}
	for i, button := range rows[0] {
		number := fmt.Sprint(i + 1)
		data, _ := button["callback_data"].(string)
		id, queue := strings.CutPrefix(data, "q:")
		if !queue || !botVideoID(id) || button["text"] != number || !strings.HasPrefix(lines[i+1], number+". ") {
			t.Errorf("invalid search result %q with button %#v", lines[i+1], button)
		}
	}
}

// The single hardest requirement: bare chat text must NEVER reach yt-dlp or the
// daemon. If this regresses, a stray sentence becomes a queued song.
func TestBareTextNeverResolvesToSong(t *testing.T) {
	rigEnv(t)
	fallback := serveFakeCtl(t)
	defer fallback.wantCalls(t)
	for _, in := range []string{
		"play something by kodak black",
		"kodak black no flockin",
		"https://www.youtube.com/watch?v=UE_-obgiWm0",
		"skip it please",
		"",
		"   ",
	} {
		t.Run(fmt.Sprintf("%q", in), func(t *testing.T) {
			rec := recordBotCtl(t)
			out, markup := handleBotCommand(in)
			rec.wantCalls(t)
			if !strings.Contains(out, "not a command") && !strings.Contains(out, "DJ bot") {
				t.Fatalf("input %q was not refused/hinted, got %q", in, out)
			}
			if markup != nil {
				// The menu keyboard is allowed for bare text.
				if kb, ok := markup.(map[string]any); ok {
					if _, has := kb["inline_keyboard"]; !has {
						t.Fatalf("input %q returned unexpected markup %#v", in, markup)
					}
				}
			}
		})
	}
}

func TestSlashCommandsAreDistinct(t *testing.T) {
	rigEnv(t)
	fallback := serveFakeCtl(t)
	defer fallback.wantCalls(t)
	for _, tc := range []struct {
		input string
		verb  string
		args  []string
	}{
		{input: "/now", verb: "now"},
		{input: "/list", verb: "list"},
		{input: "/ls", verb: "list"},
		{input: "/add song title", verb: "add", args: []string{"song", "title"}},
		{input: "/find song title", verb: "search", args: []string{"song", "title"}},
		{input: "/search song title", verb: "search", args: []string{"song", "title"}},
		{input: "/rm 2", verb: "rm", args: []string{"2"}},
		{input: "/pos 3", verb: "pos", args: []string{"3"}},
		{input: "/skip", verb: "skip"},
		{input: "/pause", verb: "pause"},
		{input: "/play", verb: "play"},
		{input: "/vol", verb: "vol"},
		{input: "/volume -10", verb: "vol", args: []string{"-10"}},
		{input: "/save", verb: "save"},
		{input: "/restore", verb: "restore"},
		{input: "/ban song title", verb: "ban", args: []string{"song", "title"}},
		{input: "/bans", verb: "bans"},
		{input: "/unban 1", verb: "unban", args: []string{"1"}},
		{input: "/startmpv saved.m3u", verb: "start", args: []string{"saved.m3u"}},
		{input: "/stop", verb: "stop"},
		{input: "/kill", verb: "stop"},
		{input: "/status", verb: "status"},
		{input: "/help"},
		{input: "/start"},
		{input: "/menu"},
		{input: "skip it please"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			rec := recordBotCtl(t)
			out, _ := handleBotCommand(tc.input)
			if tc.verb == "" {
				rec.wantCalls(t)
				return
			}
			rec.wantCalls(t, recordedCtlCall{cmd: tc.verb, args: tc.args})
			if out != "ok" {
				t.Errorf("reply = %q, want %q", out, "ok")
			}
		})
	}
}

func TestHandleCallbackRoutes(t *testing.T) {
	rigEnv(t)
	for _, tc := range []struct {
		name  string
		data  string
		toast string
		calls []recordedCtlCall
	}{
		{"queue result", "q:UE_-obgiWm0", "queueing…", []recordedCtlCall{{"add", []string{"https://www.youtube.com/watch?v=UE_-obgiWm0"}}}},
		{"volume", "vol:-10", "volume", []recordedCtlCall{{"vol", []string{"-10"}}}},
		{"restore", "restore", "restoring…", []recordedCtlCall{{cmd: "restore"}}},
		{"invalid video ID", "q:invalid", "unknown", nil},
		{"unknown button", "bogus", "unknown", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveFakeCtl(t)
			type request struct {
				path string
				body struct {
					CallbackID string `json:"callback_query_id"`
					ChatID     int64  `json:"chat_id"`
					MessageID  int    `json:"message_id"`
					Text       string `json:"text"`
					Markup     struct {
						Buttons [][]struct {
							Text string `json:"text"`
							Data string `json:"callback_data"`
						} `json:"inline_keyboard"`
					} `json:"reply_markup"`
				}
			}
			requests := make(chan request, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got := request{path: r.URL.Path}
				if r.Method != http.MethodPost {
					t.Errorf("Telegram request method = %q, want POST", r.Method)
				}
				if err := json.NewDecoder(r.Body).Decode(&got.body); err != nil {
					t.Errorf("decode Telegram request: %v", err)
				}
				select {
				case requests <- got:
				default:
					t.Error("unexpected extra Telegram request")
				}
				fmt.Fprint(w, `{"ok":true,"result":true}`)
			}))
			t.Cleanup(server.Close)
			client := &tgClient{base: server.URL + "/", http: server.Client()}
			msg := &tgMessage{MessageID: 7}
			msg.Chat.ID = 42
			allow := map[string]bool{"42": true}
			callback := &tgCallbackQuery{ID: "tap", Data: tc.data, Message: msg}

			checkReplies := func(toast, editText string) request {
				t.Helper()
				want := 1
				if editText != "" {
					want++
				}
				if got := len(requests); got != want {
					t.Fatalf("callback %q sent %d Telegram requests, want %d", callback.ID, got, want)
				}
				ack := <-requests
				if ack.path != "/answerCallbackQuery" || ack.body.CallbackID != callback.ID || ack.body.Text != toast {
					t.Errorf("unexpected callback answer: %+v", ack)
				}
				if editText == "" {
					return request{}
				}
				edit := <-requests
				if edit.path != "/editMessageText" || edit.body.ChatID != 42 || edit.body.MessageID != 7 || edit.body.Text != editText {
					t.Errorf("unexpected message edit: %+v", edit)
				}
				return edit
			}

			if tc.data == "restore" {
				client.handleCallback(callback, allow)
				rec.wantCalls(t)
				prompt := checkReplies("Confirm to continue", "Replace the current queue with the saved queue?")
				buttons := prompt.body.Markup.Buttons
				if len(buttons) != 1 || len(buttons[0]) != 2 || buttons[0][0].Text != "Confirm" {
					t.Fatalf("unexpected confirmation keyboard: %+v", buttons)
				}
				msg.Text = prompt.body.Text
				callback = &tgCallbackQuery{ID: "confirm", Data: buttons[0][0].Data, Message: msg}
			}

			client.handleCallback(callback, allow)
			rec.wantCalls(t, tc.calls...)
			var editText string
			if len(tc.calls) != 0 {
				editText = "ok"
			}
			checkReplies(tc.toast, editText)
		})
	}
}

// loadM3U is the restore fallback; a title with a comma must survive intact.
func TestLoadM3URoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.m3u")
	tracks := []Track{
		{URL: "https://a/1", Title: "Artist - Song, With A Comma"},
		{URL: "https://a/2#frag", Title: "Title #1"},
		{URL: "https://a/3", Title: ""},
	}
	if err := writeM3U(path, tracks); err != nil {
		t.Fatalf("writeM3U: %v", err)
	}
	got, err := loadM3U(path)
	if err != nil {
		t.Fatalf("loadM3U: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 tracks, got %d: %+v", len(got), got)
	}
	if got[0].Title != tracks[0].Title {
		t.Fatalf("comma title mangled: %q", got[0].Title)
	}
	if got[1].URL != tracks[1].URL {
		t.Fatalf("url with # mangled: %q", got[1].URL)
	}
	if got[2].Title != "" {
		t.Fatalf("placeholder title invented: %q", got[2].Title)
	}
}
