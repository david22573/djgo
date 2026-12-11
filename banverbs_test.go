package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	diorTitle = "Pop Smoke - Dior (Official Audio)"
	diorURL   = "https://www.youtube.com/watch?v=BBBBBBB2222"
)

func newBanTestDaemon(t *testing.T, resolve func(string) string) *daemon {
	t.Helper()
	rigEnv(t)
	liveGuard(t)
	dir := filepath.Dir(ctlSock())
	titles := newTitleCache(filepath.Join(dir, "titles.json"))
	titles.resolveFn = resolve
	return &daemon{
		sock:   mpvSock(),
		ipc:    snapshotTestIPC(t, map[string]any{"playlist": []playlistEntry{}}),
		titles: titles,
		bans:   newBanList(filepath.Join(dir, "bans.json")),
	}
}

func TestRawURLAddCannotBypassTitleBan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title string
		want  string
	}{
		{"different upload", diorTitle, "banned"},
		{"unresolved title", "", "can't verify ban list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newBanTestDaemon(t, func(url string) string {
				if url != diorURL {
					t.Errorf("resolver URL = %q, want %q", url, diorURL)
				}
				return tc.title
			})
			addTestBan(t, d.bans, "Dior", "")
			req, early := d.resolveOutsideMu(ctlRequest{ID: 17, Cmd: "add", Args: []string{diorURL}})
			if tc.title == "" {
				if early == nil || early.ID != req.ID || !strings.Contains(early.Err, tc.want) {
					t.Fatalf("unresolved URL reply = %+v, want %q", early, tc.want)
				}
			} else {
				if early != nil {
					t.Fatalf("resolved URL returned an early reply: %+v", early)
				}
				if _, err := d.add(req.Args[0]); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("add error = %v, want %q", err, tc.want)
				}
			}
			if got := d.ipc.nextID; got != 0 {
				t.Fatalf("refused add sent %d mpv commands, including a possible loadfile", got)
			}
		})
	}

	t.Run("ban added after lookup", func(t *testing.T) {
		d := newBanTestDaemon(t, func(string) string { return "" })
		req, early := d.resolveOutsideMu(ctlRequest{Cmd: "add", Args: []string{diorURL}})
		if early != nil {
			t.Fatalf("unexpected early reply with an empty ban list: %+v", early)
		}
		addTestBan(t, d.bans, "Dior", "")
		if _, err := d.add(req.Args[0]); err == nil || !strings.Contains(err.Error(), "can't verify ban list") {
			t.Fatalf("add error = %v, want an unresolved-title error", err)
		}
		if got := d.ipc.nextID; got != 0 {
			t.Fatalf("refused add sent %d mpv commands", got)
		}
	})
}

func TestBanRawURLResolvesTitle(t *testing.T) {
	d := newBanTestDaemon(t, func(string) string { return diorTitle })
	req, early := d.resolveOutsideMu(ctlRequest{Cmd: "ban", Args: []string{diorURL}})
	if early != nil {
		t.Fatalf("resolved URL returned an early reply: %+v", early)
	}
	rep, _ := d.handle(req)
	if rep.Err != "" || !strings.Contains(rep.Out, diorTitle) {
		t.Fatalf("ban reply = %+v", rep)
	}
	other := "https://www.youtube.com/watch?v=AAAAAAA1111"
	if e := newBanList(d.bans.path).match("Pop Smoke - Dior", other); e == nil || e.ID != "BBBBBBB2222" {
		t.Fatalf("persisted ban did not cover another upload: %+v", e)
	}
}

func TestBanPersistenceWarningsInReplies(t *testing.T) {
	d := newBanTestDaemon(t, func(string) string { return diorTitle })
	d.bans.path = blockedBanPath(t)
	req, early := d.resolveOutsideMu(ctlRequest{Cmd: "ban", Args: []string{diorURL}})
	if early != nil {
		t.Fatalf("ban returned an early reply: %+v", early)
	}
	rep, _ := d.handle(req)
	if !strings.Contains(rep.Err, "banned but NOT persisted") || !strings.Contains(rep.Out, "purged 0 from queue") {
		t.Fatalf("ban reply = %+v, want persistence warning and purge count", rep)
	}
	rep, _ = d.handle(ctlRequest{Cmd: "unban", Args: []string{"1"}})
	if !strings.Contains(rep.Err, "unbanned but NOT persisted") {
		t.Fatalf("unban reply = %+v, want persistence warning", rep)
	}
}

func TestPurgeBannedRestoresPosition(t *testing.T) {
	rigEnv(t)
	sock, _ := startRig(t)
	dir := filepath.Dir(sock)
	d := &daemon{
		sock:   sock,
		titles: newTitleCache(filepath.Join(dir, "titles.json")),
		bans:   newBanList(filepath.Join(dir, "bans.json")),
	}
	c, err := d.client()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	files := []string{
		filepath.Join(dir, "banned.wav"),
		filepath.Join(dir, "playing.wav"),
		filepath.Join(dir, "next.wav"),
	}
	for _, path := range files {
		writeBanTestAudio(t, path)
		banRigCall(t, c, "loadfile", path, "append")
	}
	banRigCall(t, c, "set_property", "playlist-pos", 1)
	waitBanRigTrack(t, c, files[1])
	d.titles.set(files[0], "Banned track")
	addTestBan(t, d.bans, "Banned track", "")
	removed, err := d.purgeBanned()
	if err != nil || removed != 1 {
		t.Fatalf("purgeBanned() = (%d, %v), want one removal", removed, err)
	}
	waitBanRigSnapshot(t, d, files[1])
	waitBanRigTrack(t, c, files[1])
	if pos, err := d.pos(c); err != nil || pos != 0 {
		t.Fatalf("position after purge = (%d, %v), want 0", pos, err)
	}
	if pl, err := d.playlist(c); err != nil || len(pl) != 2 || pl[1].Filename != files[2] {
		t.Fatalf("playlist after purge = (%+v, %v)", pl, err)
	}

	// When the playing track is the last remaining entry, report its removal.
	banRigCall(t, c, "playlist-remove", 1)
	d.titles.set(files[1], "Playing track")
	rep, _ := d.handle(ctlRequest{Cmd: "ban", Args: []string{"1"}})
	if rep.Err != "" || !strings.Contains(rep.Out, "currently playing track was removed") {
		t.Fatalf("ban reply = %+v, want confirmation that the playing track was removed", rep)
	}
	if pl, err := d.playlist(c); err != nil || len(pl) != 0 {
		t.Fatalf("playlist after banning the only remaining track = (%+v, %v)", pl, err)
	}
}

func writeBanTestAudio(t *testing.T, path string) {
	t.Helper()
	const rate, samples = 8000, 8000
	wav := make([]byte, 44+2*samples)
	copy(wav[0:], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
	copy(wav[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(wav[16:], 16) // PCM format section size
	binary.LittleEndian.PutUint16(wav[20:], 1)  // PCM
	binary.LittleEndian.PutUint16(wav[22:], 1)  // mono
	binary.LittleEndian.PutUint32(wav[24:], rate)
	binary.LittleEndian.PutUint32(wav[28:], rate*2)
	binary.LittleEndian.PutUint16(wav[32:], 2)  // bytes per sample frame
	binary.LittleEndian.PutUint16(wav[34:], 16) // bits per sample
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], 2*samples)
	if err := os.WriteFile(path, wav, 0o600); err != nil {
		t.Fatal(err)
	}
}

func banRigCall(t *testing.T, c *ipcClient, args ...any) {
	t.Helper()
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	if _, status, err := c.Call(ctx, args...); err != nil || status != "success" {
		t.Fatalf("mpv %v: %q, %v", args, status, err)
	}
}

func waitBanRigTrack(t *testing.T, c *ipcClient, want string) {
	t.Helper()
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	for ctx.Err() == nil {
		if path, err := c.PropString(ctx, "path"); err == nil && path == want {
			if _, err := c.PropFloat(ctx, "time-pos"); err == nil {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("mpv did not load %s", want)
}

func waitBanRigSnapshot(t *testing.T, d *daemon, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d.snapMu.Lock()
		at, err := d.lastSnapAt, d.lastSnapErr
		d.snapMu.Unlock()
		if !at.IsZero() {
			if err != nil {
				t.Fatal(err)
			}
			s, err := loadSnapshot(stateFile())
			if err != nil || s.Pos != 0 || len(s.Tracks) != 2 || s.Tracks[0].URL != want {
				t.Fatalf("snapshot after purge = (%+v, %v), want current track %s at 0", s, err, want)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("mpv purge snapshot did not finish")
}

func TestPersistBannedPlaylistsRemapsSnapshotPos(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	d := &daemon{bans: newBanList(filepath.Join(filepath.Dir(ctlSock()), "bans.json"))}
	tracks := []Track{{URL: "a", Title: "Dior"}, {URL: "b", Title: "Middle"}, {URL: "c", Title: "Last"}}
	seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Pos: 1, TimePos: 42, Paused: true})
	addTestBan(t, d.bans, "Dior", "")
	if err := d.persistBannedPlaylists(); err != nil {
		t.Fatal(err)
	}
	snap, err := loadSnapshot(stateFile())
	if err != nil || len(snap.Tracks) != 2 || snap.Pos != 0 || snap.Tracks[0].URL != "b" || snap.TimePos != 42 || !snap.Paused {
		t.Fatalf("filtered snapshot = (%+v, %v), want the surviving current track at index 0", snap, err)
	}

	addTestBan(t, d.bans, "Middle", "")
	if err := d.persistBannedPlaylists(); err != nil {
		t.Fatal(err)
	}
	snap, err = loadSnapshot(stateFile())
	if err != nil || len(snap.Tracks) != 1 || snap.Pos != 0 || snap.Tracks[0].URL != "c" || snap.TimePos != 0 {
		t.Fatalf("filtered snapshot = (%+v, %v), want the next track without the old offset", snap, err)
	}
}

func TestPersistBannedPlaylistsPreservesAllBannedFiles(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	d := &daemon{bans: newBanList(filepath.Join(filepath.Dir(ctlSock()), "bans.json"))}
	tracks := []Track{{URL: diorURL, Title: diorTitle}}
	addTestBan(t, d.bans, "Dior", "")
	before := map[string][]byte{
		stateFile(): seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Pos: 0}),
	}
	for _, name := range []string{".autosave.m3u", ".restore.m3u"} {
		path := filepath.Join(playlistDir(), name)
		if err := writeM3U(path, tracks); err != nil {
			t.Fatal(err)
		}
		buf, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = buf
	}
	if err := d.persistBannedPlaylists(); err != nil {
		t.Fatal(err)
	}
	for path, buf := range before {
		assertSnapshotBytes(t, path, buf)
	}
}
