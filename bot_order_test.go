package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func useTestBotOffset(t *testing.T) string {
	t.Helper()
	oldPath := botOffsetPath
	botOffsetPath = filepath.Join(t.TempDir(), "bot.offset")
	t.Cleanup(func() { botOffsetPath = oldPath })
	return botOffsetPath
}

func orderTestMessage(chatID int64, text string) *tgMessage {
	m := &tgMessage{MessageID: 7, Text: text}
	m.Chat.ID = chatID
	return m
}

func orderTestTelegram(t *testing.T, handler http.HandlerFunc) *tgClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 2 * time.Second
	return &tgClient{base: server.URL + "/", http: client}
}

type orderTestReply struct {
	method string
	Text   string `json:"text"`
	Markup struct {
		Buttons [][]struct {
			Data string `json:"callback_data"`
		} `json:"inline_keyboard"`
	} `json:"reply_markup"`
}

func captureOrderTestReplies(t *testing.T) (*tgClient, <-chan orderTestReply) {
	t.Helper()
	replies := make(chan orderTestReply, 16)
	client := orderTestTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		reply := orderTestReply{method: r.URL.Path}
		if err := json.NewDecoder(r.Body).Decode(&reply); err != nil {
			t.Errorf("decode %s: %v", r.URL.Path, err)
		}
		select {
		case replies <- reply:
		default:
			t.Error("unexpected extra Telegram reply")
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	return client, replies
}

func awaitBotTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case result := <-ch:
		return result
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for bot test")
		var zero T
		return zero
	}
}

func checkBotTestOffset(t *testing.T, want int) {
	t.Helper()
	if got, err := readOffsetOrFail(); err != nil || got != want {
		t.Fatalf("read offset = %d, %v, want %d", got, err, want)
	}
}

func TestChatLaneKeepsOrder(t *testing.T) {
	useTestBotOffset(t)
	rec := recordBotCtl(t)
	botCtl = func(cmd string, args []string, timeout time.Duration) string {
		time.Sleep(time.Duration(rand.Intn(21)) * time.Millisecond)
		return rec.call(cmd, args, timeout)
	}
	client, _ := captureOrderTestReplies(t)
	d := newBotDispatcher(client, map[string]bool{"42": true}, 0)
	var done []<-chan struct{}
	for i, verb := range []string{"pause", "play", "skip", "pause"} {
		u := tgUpdate{UpdateID: i + 1}
		if verb == "skip" {
			u.CallbackQuery = &tgCallbackQuery{ID: "skip-tap", Data: verb, Message: orderTestMessage(42, "menu")}
		} else {
			u.Message = orderTestMessage(42, "/"+verb)
		}
		done = append(done, d.dispatch(u))
	}
	for _, ch := range done {
		awaitBotTest(t, ch)
	}
	rec.wantCalls(t, recordedCtlCall{cmd: "pause"}, recordedCtlCall{cmd: "play"}, recordedCtlCall{cmd: "skip"}, recordedCtlCall{cmd: "pause"})
	checkBotTestOffset(t, 5)
}

func TestCrossChatStillParallel(t *testing.T) {
	useTestBotOffset(t)
	const callTime = 200 * time.Millisecond
	rec := recordBotCtl(t)
	botCtl = func(cmd string, args []string, timeout time.Duration) string {
		time.Sleep(callTime)
		return rec.call(cmd, args, timeout)
	}
	client, _ := captureOrderTestReplies(t)
	d := newBotDispatcher(client, map[string]bool{"42": true, "43": true}, 0)
	start := time.Now()
	first := d.dispatch(tgUpdate{UpdateID: 1, Message: orderTestMessage(42, "/pause")})
	second := d.dispatch(tgUpdate{UpdateID: 2, Message: orderTestMessage(43, "/pause")})
	awaitBotTest(t, first)
	awaitBotTest(t, second)
	if elapsed := time.Since(start); elapsed >= 2*callTime {
		t.Errorf("two %s calls took %s", callTime, elapsed)
	}
	rec.wantCalls(t, recordedCtlCall{cmd: "pause"}, recordedCtlCall{cmd: "pause"})
}

func TestOffsetNotPersistedBeforeHandler(t *testing.T) {
	useTestBotOffset(t)
	if err := writeOffset(41); err != nil {
		t.Fatal(err)
	}
	rec := recordBotCtl(t)
	started, controllerRelease, replyStarted, replyRelease := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	releaseController := sync.OnceFunc(func() { close(controllerRelease) })
	releaseReply := sync.OnceFunc(func() { close(replyRelease) })
	botCtl = func(cmd string, args []string, timeout time.Duration) string {
		if cmd == "pause" {
			close(started)
			<-controllerRelease
		}
		return rec.call(cmd, args, timeout)
	}
	client := orderTestTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ChatID int64 `json:"chat_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode reply: %v", err)
		}
		if r.URL.Path == "/sendMessage" && req.ChatID == 42 {
			close(replyStarted)
			<-replyRelease
		}
		fmt.Fprint(w, `{"ok":true,"result":true}`)
	})
	d := newBotDispatcher(client, map[string]bool{"42": true, "43": true}, 41)
	first := d.dispatch(tgUpdate{UpdateID: 41, Message: orderTestMessage(42, "/pause")})
	// The ID gap represents Telegram's delivery order, where IDs may skip.
	second := d.dispatch(tgUpdate{UpdateID: 43, Message: orderTestMessage(43, "/play")})
	t.Cleanup(func() {
		releaseController()
		releaseReply()
		awaitBotTest(t, first)
		awaitBotTest(t, second)
	})
	awaitBotTest(t, started)
	awaitBotTest(t, second)
	checkBotTestOffset(t, 41)
	releaseController()
	awaitBotTest(t, replyStarted)
	checkBotTestOffset(t, 41)
	releaseReply()
	awaitBotTest(t, first)
	checkBotTestOffset(t, 44)
}

func TestOffsetPollAcknowledgesOnlyCompletedUpdates(t *testing.T) {
	useTestBotOffset(t)
	rec := recordBotCtl(t)
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	botCtl = func(cmd string, args []string, timeout time.Duration) string {
		<-release
		return rec.call(cmd, args, timeout)
	}
	requested := make(chan int, 16)
	client := orderTestTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/getUpdates" {
			fmt.Fprint(w, `{"ok":true,"result":true}`)
			return
		}
		var req struct {
			Offset int `json:"offset"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode poll: %v", err)
		}
		select {
		case requested <- req.Offset:
		default:
			t.Error("unexpected extra poll")
		}
		if req.Offset > 41 {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"ok":false,"description":"Conflict"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"result":[{"update_id":41,"message":{"chat":{"id":42},"text":"/pause"}}]}`)
	})
	result := make(chan error, 1)
	go func() { result <- client.pollUpdates(map[string]bool{"42": true}, 41); close(result) }()
	t.Cleanup(func() {
		finish()
		awaitBotTest(t, result)
	})
	for i := 0; i < 2; i++ {
		if got := awaitBotTest(t, requested); got != 41 {
			t.Fatalf("poll sent offset %d before the handler finished", got)
		}
	}
	finish()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case offset := <-requested:
			if offset == 42 {
				err := awaitBotTest(t, result)
				if err == nil || !strings.Contains(err.Error(), "conflict") {
					t.Fatalf("poll exit = %v, want conflict", err)
				}
				rec.wantCalls(t, recordedCtlCall{cmd: "pause"})
				return
			}
		case <-deadline:
			t.Fatal("poll did not acknowledge completed update")
		}
	}
}

func TestCorruptOffsetRefusesStart(t *testing.T) {
	path := useTestBotOffset(t)
	checkBotTestOffset(t, 0)
	for _, invalid := range []string{"12x\n", "", "-1\n"} {
		if err := os.WriteFile(path, []byte(invalid), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readOffsetOrFail(); err == nil || !strings.Contains(err.Error(), "corrupt") {
			t.Errorf("read offset %q returned %v, want corrupt error", invalid, err)
		}
	}
}

func TestOffsetWriteErrorLeavesNoTempFile(t *testing.T) {
	path := useTestBotOffset(t)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	d := newBotDispatcher(&tgClient{}, nil, 11)
	awaitBotTest(t, d.dispatch(tgUpdate{UpdateID: 11}))
	if offset, err := d.checkpoint(); offset != 11 || err == nil || !strings.Contains(err.Error(), "persist bot.offset") {
		t.Errorf("checkpoint after failed write = %d, %v, want 11 and a persistence error", offset, err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) || !entries[0].IsDir() {
		t.Errorf("offset write left unexpected entries: %v", entries)
	}
}

func openTestConfirmation(t *testing.T, client *tgClient, replies <-chan orderTestReply, rec *recordingCtl, msg *tgMessage, verb string, allow map[string]bool) string {
	t.Helper()
	client.handleCallback(&tgCallbackQuery{ID: "open-" + verb, Data: verb, Message: msg}, allow)
	rec.wantCalls(t)
	ack, edit := awaitBotTest(t, replies), awaitBotTest(t, replies)
	if ack.method != "/answerCallbackQuery" || edit.method != "/editMessageText" {
		t.Fatalf("first tap sent %q and %q, want callback answer then message edit", ack.method, edit.method)
	}
	rows := edit.Markup.Buttons
	if len(rows) != 1 || len(rows[0]) != 2 || rows[0][1].Data != "cfm:no" {
		t.Fatalf("invalid confirmation keyboard: %+v", rows)
	}
	data := rows[0][0].Data
	ts, ok := strings.CutPrefix(data, "cfm:"+verb+":")
	if unix, err := strconv.ParseInt(ts, 10, 64); !ok || err != nil || time.Since(time.Unix(unix, 0)) > 5*time.Second {
		t.Fatalf("invalid %s confirmation data: %q", verb, data)
	}
	return data
}

func TestStopCallbackNeedsConfirmation(t *testing.T) {
	client, replies := captureOrderTestReplies(t)
	rec := recordBotCtl(t)
	msg := orderTestMessage(42, "menu")
	allow := map[string]bool{"42": true}
	data := openTestConfirmation(t, client, replies, rec, msg, "stop", allow)
	client.handleCallback(&tgCallbackQuery{ID: "confirm", Data: data, Message: msg}, allow)
	client.handleCallback(&tgCallbackQuery{ID: "confirm-again", Data: data, Message: msg}, allow)
	rec.wantCalls(t, recordedCtlCall{cmd: "stop"})
}

func TestConfirmRestoreNeedsConfirmation(t *testing.T) {
	client, replies := captureOrderTestReplies(t)
	rec := recordBotCtl(t)
	msg := orderTestMessage(42, "menu")
	allow := map[string]bool{"42": true, "43": true}
	data := openTestConfirmation(t, client, replies, rec, msg, "restore", allow)
	otherMessage := *msg
	otherMessage.MessageID++
	client.handleCallback(&tgCallbackQuery{ID: "wrong-chat", Data: data, Message: orderTestMessage(43, "menu")}, allow)
	client.handleCallback(&tgCallbackQuery{ID: "wrong-message", Data: data, Message: &otherMessage}, allow)
	rec.wantCalls(t)
	client.handleCallback(&tgCallbackQuery{ID: "confirm", Data: data, Message: msg}, allow)
	rec.wantCalls(t, recordedCtlCall{cmd: "restore"})
}

func TestConfirmExpired(t *testing.T) {
	client, replies := captureOrderTestReplies(t)
	rec := recordBotCtl(t)
	pending := pendingConfirm{verb: "stop", opened: time.Now().Add(-120 * time.Second)}
	client.pendingConfirms = map[confirmMessage]pendingConfirm{{chatID: 42, messageID: 7}: pending}
	client.lastSeenSweep = time.Now()
	msg := orderTestMessage(42, confirmPrompts["stop"])
	client.handleCallback(&tgCallbackQuery{ID: "expired", Data: pending.data(), Message: msg}, map[string]bool{"42": true})
	rec.wantCalls(t)
	if ack := awaitBotTest(t, replies); !strings.Contains(ack.Text, "expired") {
		t.Errorf("expired confirmation reply = %q", ack.Text)
	}
	if edit := awaitBotTest(t, replies); edit.method != "/editMessageText" || edit.Text != botHelp {
		t.Errorf("expired confirmation did not restore the menu: %+v", edit)
	}
}

func TestConfirmCancelRestoresMenu(t *testing.T) {
	client, replies := captureOrderTestReplies(t)
	rec := recordBotCtl(t)
	msg := orderTestMessage(42, "menu")
	allow := map[string]bool{"42": true}
	data := openTestConfirmation(t, client, replies, rec, msg, "stop", allow)
	client.handleCallback(&tgCallbackQuery{ID: "cancel", Data: "cfm:no", Message: msg}, allow)
	awaitBotTest(t, replies)
	edit := awaitBotTest(t, replies)
	if edit.method != "/editMessageText" || edit.Text != botHelp || len(edit.Markup.Buttons) != len(kbMenu()["inline_keyboard"].([][]map[string]any)) {
		t.Errorf("cancel did not restore the menu: %+v", edit)
	}
	client.handleCallback(&tgCallbackQuery{ID: "after-cancel", Data: data, Message: msg}, allow)
	rec.wantCalls(t)
}

func TestCallbackDeduped(t *testing.T) {
	client, _ := captureOrderTestReplies(t)
	rec := recordBotCtl(t)
	allow := map[string]bool{"42": true}
	cq := &tgCallbackQuery{ID: "same-tap", Data: "q:UE_-obgiWm0", Message: orderTestMessage(42, "results")}
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client.handleCallback(cq, allow)
		}()
	}
	wg.Wait()
	rec.wantCalls(t, recordedCtlCall{cmd: "add", args: []string{"https://www.youtube.com/watch?v=UE_-obgiWm0"}})
}
