package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFilterBannedTracksRemapsPos(t *testing.T) {
	orig := []Track{{Title: "A"}, {Title: "B"}, {Title: "C"}, {Title: "D"}, {Title: "E"}}
	keep, pos := filterBannedTracks(orig, 3, func(t Track) bool { return t.Title == "B" })
	if len(keep) != 4 || pos != 2 || keep[pos].Title != "D" {
		t.Fatalf("filter = (%v, %d), want four tracks with D at index 2", keep, pos)
	}
}

func TestFilterBannedTracksPosAtEnd(t *testing.T) {
	orig := []Track{{Title: "A"}, {Title: "B"}, {Title: "C"}, {Title: "D"}}
	keep, pos := filterBannedTracks(orig, 3, func(t Track) bool { return t.Title == "C" || t.Title == "D" })
	if len(keep) != 2 || pos != 1 || keep[pos].Title != "B" {
		t.Fatalf("filter = (%v, %d), want two tracks with B at index 1", keep, pos)
	}
}

func TestRestoreRejectsFullyBanned(t *testing.T) {
	d, c := restoreRig(t)
	live := restoreAudio(t, 3)
	banRigCall(t, c, "loadfile", live[0].URL, "replace")
	for _, track := range live[1:] {
		banRigCall(t, c, "loadfile", track.URL, "append")
	}
	waitBanRigTrack(t, c, live[0].URL)
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	oldPlaylist, err := c.Prop(ctx, "playlist")
	if err != nil {
		t.Fatal(err)
	}
	snap := Snapshot{Tracks: []Track{
		{URL: "banned-one.wav", Title: "banned one"},
		{URL: "banned-two.wav", Title: "banned two"},
	}}
	addTestBan(t, d.bans, "banned one", "")
	addTestBan(t, d.bans, "banned two", "")
	seedSnapshot(t, stateFile(), snap)
	oldBytes, err := os.ReadFile(stateFile())
	if err != nil {
		t.Fatal(err)
	}

	rep, after := beginTestRestore(d)
	if after != nil || rep.ID != 42 || rep.Err != errRestoreAllBanned.Error() {
		t.Fatalf("restore = %+v, want queue untouched error and no continuation", rep)
	}
	gotCount, countErr := c.PropInt(ctx, "playlist-count")
	if countErr != nil || gotCount != 3 {
		t.Fatalf("playlist-count = %d, %v, want 3", gotCount, countErr)
	}
	newPlaylist, err := c.Prop(ctx, "playlist")
	if err != nil || !bytes.Equal(newPlaylist, oldPlaylist) {
		t.Fatalf("playlist changed from %s to %s, %v", oldPlaylist, newPlaylist, err)
	}
	newBytes, err := os.ReadFile(stateFile())
	if err != nil || !bytes.Equal(newBytes, oldBytes) {
		t.Fatalf("snapshot changed from %s to %s, %v", oldBytes, newBytes, err)
	}
	if _, err := os.Stat(filepath.Join(playlistDir(), ".restore.m3u")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restore wrote .restore.m3u: %v", err)
	}
}

func TestRestoreSetsUnpause(t *testing.T) {
	d, c := restoreRig(t)
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	if paused, err := c.PropBool(ctx, "pause"); err != nil || !paused {
		t.Fatalf("rig pause = %t, %v, want true", paused, err)
	}
	tracks := restoreAudio(t, 1)
	seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Paused: false})
	rep := runTestRestore(t, d)
	if rep.Out != "restored 1 tracks at #1" {
		t.Fatalf("restore reply = %+v", rep)
	}
	if paused, err := c.PropBool(ctx, "pause"); err != nil || paused {
		t.Fatalf("restored pause = %t, %v, want false", paused, err)
	}
}

func TestRestoreLandsOnTargetTrack(t *testing.T) {
	d, c := restoreRig(t)
	tracks := restoreAudio(t, 4)
	seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Pos: 2, Paused: true})
	rep := runTestRestore(t, d)
	if rep.Out != "restored 4 tracks at #3" {
		t.Fatalf("restore reply = %+v", rep)
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	pos, err := c.PropInt(ctx, "playlist-pos")
	if err != nil || pos != 2 {
		t.Fatalf("playlist-pos = %d, %v, want 2", pos, err)
	}
	pl, err := readPlaylist(ctx, c)
	if err != nil || len(pl) != 4 || pl[pos].Filename != tracks[2].URL {
		t.Fatalf("playlist = %+v, %v, want target %s at index 2", pl, err, tracks[2].URL)
	}
}

func TestRestoreResumesFilteredTrack(t *testing.T) {
	d, c := restoreRig(t)
	tracks := restoreAudio(t, 4)
	addTestBan(t, d.bans, tracks[1].Title, "")
	banRigCall(t, c, "loadfile", tracks[0].URL, "replace")
	waitBanRigTrack(t, c, tracks[0].URL)
	banRigCall(t, c, "set_property", "pause", false)
	seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Pos: 2, Paused: true, TimePos: 3.5})
	rep := runTestRestore(t, d)
	if rep.Out != "restored 3 tracks at #2 (0:03 in)" {
		t.Fatalf("restore reply = %+v", rep)
	}
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	path, err := c.PropString(ctx, "path")
	if err != nil || path != tracks[2].URL {
		t.Fatalf("playing = %q, %v, want %q", path, err, tracks[2].URL)
	}
	if paused, err := c.PropBool(ctx, "pause"); err != nil || !paused {
		t.Fatalf("restored pause = %t, %v, want true", paused, err)
	}
	saved, err := loadSnapshot(stateFile())
	if err != nil || len(saved.Tracks) != 3 || saved.Pos != 1 || saved.Tracks[1].URL != tracks[2].URL || math.Abs(saved.TimePos-3.5) > 0.15 {
		t.Fatalf("snapshot after restore = %+v, %v", saved, err)
	}
	for ctx.Err() == nil {
		offset, err := c.PropFloat(ctx, "time-pos")
		if err == nil && math.Abs(offset-3.5) <= 0.15 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("restored track did not reach offset 3.5 seconds")
}

func TestRestoreWarnsWhenCurrentTrackIsBanned(t *testing.T) {
	d, c := restoreRig(t)
	tracks := restoreAudio(t, 3)
	addTestBan(t, d.bans, tracks[2].Title, "")
	seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Pos: 2, Paused: true, TimePos: 3.5})
	rep := runTestRestore(t, d)
	if rep.Out != "restored 2 tracks at #2\nrestore: current track was banned, starting at #2" {
		t.Fatalf("restore reply = %+v", rep)
	}
	waitBanRigTrack(t, c, tracks[1].URL)
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	if offset, err := c.PropFloat(ctx, "time-pos"); err != nil || offset >= 2 {
		t.Fatalf("replacement track offset = %g, %v, want start of track", offset, err)
	}
}

func TestRestoreUsesRelativeAutosaveTracks(t *testing.T) {
	d, c := restoreRig(t)
	file := filepath.Join(playlistDir(), "relative.wav")
	if err := os.MkdirAll(playlistDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	writeBanTestAudio(t, file)
	if err := writeM3U(filepath.Join(playlistDir(), ".autosave.m3u"), []Track{{URL: "relative.wav"}}); err != nil {
		t.Fatal(err)
	}
	rep := runTestRestore(t, d)
	if rep.Out != "restored 1 tracks at #1 (from .autosave.m3u)" {
		t.Fatalf("restore reply = %+v", rep)
	}
	waitBanRigTrack(t, c, file)
}

func TestRestoreStartsScratchMPV(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	// startMPV finds this wrapper via PATH. It records just the process it
	// launched and isolates mpv from the user's audio device and config.
	realMPV, err := exec.LookPath("mpv")
	if err != nil {
		t.Fatal(err)
	}
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(mpvSock())
	pidFile := filepath.Join(dir, "mpv.pid")
	t.Setenv("D4_MPV_EXE", realMPV)
	t.Setenv("D4_MPV_PID", pidFile)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	wrapper := "#!" + shell + `
printf '%s\n' "$$" > "$D4_MPV_PID"
exec "$D4_MPV_EXE" --no-config --ao=null --pause "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "mpv"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	sock := mpvSock()
	d := &daemon{sock: sock, ctl: ctlSock()}
	t.Cleanup(func() {
		if d.ipc != nil {
			d.ipc.Close()
		}
		if raw, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				if process, err := os.FindProcess(pid); err == nil {
					_ = process.Kill()
					_ = process.Release()
				}
			}
		}
		_ = os.Remove(sock)
	})
	tracks := restoreAudio(t, 3)
	seedSnapshot(t, stateFile(), Snapshot{Tracks: tracks, Pos: 2, Paused: true})
	rep, after := beginTestRestore(d)
	if rep.Err != "" || after == nil || socketAlive(sock) {
		t.Fatalf("begin = %+v, want cold launch deferred to continuation", rep)
	}
	rep = after(rep)
	if rep.Err != "" || rep.Out != "restored 3 tracks at #3" || d.instPid == 0 {
		t.Fatalf("cold restore = %+v, mpv PID %d", rep, d.instPid)
	}
	waitBanRigTrack(t, d.ipc, tracks[2].URL)
	waitRestoreSnapshot(t, d)
}

type restoreTestView struct {
	fakeMPV
	playlist func() string
	propInt  func(context.Context, string) (int, error)
	call     func(args ...any) (json.RawMessage, string, error)
}

func (v restoreTestView) PropString(ctx context.Context, name string) (string, error) {
	if name == "playlist" && v.playlist != nil {
		return v.playlist(), nil
	}
	return v.fakeMPV.PropString(ctx, name)
}

func (v restoreTestView) PropInt(ctx context.Context, name string) (int, error) {
	if v.propInt != nil {
		return v.propInt(ctx, name)
	}
	return v.fakeMPV.PropInt(ctx, name)
}

func (v restoreTestView) Call(_ context.Context, args ...any) (json.RawMessage, string, error) {
	return v.call(args...)
}

func TestRestoreWaitsForTargetEntry(t *testing.T) {
	props := fakeMPV{"playlist-pos": 1, "playlist-playing-pos": 0, "duration": 180.0}
	reads := 0
	v := restoreTestView{fakeMPV: props, playlist: func() string {
		reads++
		switch reads {
		case 1:
			return `[{"filename":"old"},{"filename":"wrong"}]`
		case 2:
			return `[{"filename":"old"},{"filename":"target"}]`
		default:
			props["playlist-playing-pos"] = 1
			return `[{"filename":"old"},{"filename":"target"}]`
		}
	}}
	if ok, err := waitEntryLoaded(v, jumpTarget{Idx: 1, File: "target"}, time.Second); err != nil || !ok || reads != 3 {
		t.Fatalf("wait = %t, %v after %d reads, want loaded only after the target is playing", ok, err, reads)
	}
}

func TestRestorePropagatesSetPosError(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		err    error
		want   string
	}{
		{name: "transport", err: errors.New("position write failed"), want: "position write failed"},
		{name: "mpv", status: "error accessing property", want: "error accessing property"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &daemon{}
			v := restoreTestView{fakeMPV: fakeMPV{"playlist-count": 2}, call: func(args ...any) (json.RawMessage, string, error) {
				if !reflect.DeepEqual(args, []any{"set_property", "playlist-pos", 1}) {
					t.Fatalf("unexpected IPC command %v", args)
				}
				return nil, tc.status, tc.err
			}}
			rep := d.finishRestore(ctlReply{ID: 42}, v, restorePlan{count: 2, want: jumpTarget{Idx: 1}})
			if rep.ID != 42 || rep.Out != "" || !strings.Contains(rep.Err, tc.want) {
				t.Fatalf("restore reply = %+v, want error containing %q", rep, tc.want)
			}
		})
	}
}

func TestRestoreSurfacesSeekAndPauseFailures(t *testing.T) {
	d := &daemon{}
	v := restoreTestView{
		fakeMPV: fakeMPV{
			"playlist-count": 1, "playlist-pos": 0, "playlist-playing-pos": 0,
			"playlist": `[{"filename":"target"}]`, "duration": 10.0,
		},
	}
	var commands [][]any
	v.call = func(args ...any) (json.RawMessage, string, error) {
		commands = append(commands, args)
		switch args[1] {
		case "time-pos":
			return nil, "error accessing property", nil
		case "pause":
			return nil, "", errors.New("pause write failed")
		}
		return nil, "success", nil
	}
	rep := d.finishRestore(ctlReply{}, v, restorePlan{count: 1, want: jumpTarget{File: "target"}, timePos: 3})
	want := [][]any{{"set_property", "playlist-pos", 0}, {"set_property", "time-pos", 3.0}, {"set_property", "pause", false}}
	if !reflect.DeepEqual(commands, want) {
		t.Fatalf("commands = %v, want %v", commands, want)
	}
	if rep.Err != "" || rep.Out != "restored 1 tracks at #1\nseek to 0:03 failed: error accessing property\nset pause to false failed: pause write failed" {
		t.Fatalf("restore reply = %+v, want seek and pause warnings", rep)
	}
}

func TestRestoreStopsAfterMPVRestartDuringWait(t *testing.T) {
	d := &daemon{}
	props := fakeMPV{"playlist-count": 1}
	v := restoreTestView{
		fakeMPV: props,
		propInt: func(ctx context.Context, name string) (int, error) {
			if !d.mu.TryLock() {
				t.Fatal("restore held mu while waiting for mpv")
			}
			d.lifeMu.Lock()
			d.bumpGen(100)
			d.lifeMu.Unlock()
			d.mu.Unlock()
			return props.PropInt(ctx, name)
		},
		call: func(args ...any) (json.RawMessage, string, error) {
			t.Fatalf("restore sent %v after mpv restarted", args)
			return nil, "", nil
		},
	}
	rep := d.finishRestore(ctlReply{ID: 42}, v, restorePlan{count: 1})
	if rep.ID != 42 || rep.Out != "" || rep.Err != "mpv restarted during restore" {
		t.Fatalf("restore reply = %+v, want restart error", rep)
	}
}

func restoreRig(t *testing.T) (*daemon, *ipcClient) {
	t.Helper()
	rigEnv(t)
	liveGuard(t)
	sock := mpvSock()
	t.Cleanup(func() { _ = os.Remove(sock) })
	startLifecycleRig(t)
	c, err := dialIPC(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	d := &daemon{
		sock: sock, ctl: ctlSock(),
		bans: newBanList(filepath.Join(filepath.Dir(sock), "bans.json")),
	}
	t.Cleanup(func() {
		if d.ipc != nil {
			d.ipc.Close()
		}
	})
	return d, c
}

func restoreAudio(t *testing.T, count int) []Track {
	t.Helper()
	tracks := make([]Track, 0, count)
	for i := 0; i < count; i++ {
		path := filepath.Join(filepath.Dir(mpvSock()), fmt.Sprintf("track-%d.wav", i+1))
		writeBanTestAudio(t, path)
		oneSecond, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data := bytes.Repeat(oneSecond[44:], 8)
		wav := append(oneSecond[:44:44], data...)
		binary.LittleEndian.PutUint32(wav[4:], uint32(len(wav)-8))
		binary.LittleEndian.PutUint32(wav[40:], uint32(len(data)))
		if err := os.WriteFile(path, wav, 0o600); err != nil {
			t.Fatal(err)
		}
		tracks = append(tracks, Track{URL: path, Title: fmt.Sprintf("Fixture %d", i+1)})
	}
	return tracks
}

func beginTestRestore(d *daemon) (ctlReply, func(ctlReply) ctlReply) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handle(ctlRequest{ID: 42, Cmd: "restore"})
}

func runTestRestore(t *testing.T, d *daemon) ctlReply {
	t.Helper()
	rep, after := beginTestRestore(d)
	if after == nil {
		t.Fatalf("restore did not reach the continuation: %+v", rep)
	}
	rep = after(rep)
	if rep.ID != 42 || rep.Err != "" {
		t.Fatalf("restore reply = %+v", rep)
	}
	waitRestoreSnapshot(t, d)
	return rep
}

func waitRestoreSnapshot(t *testing.T, d *daemon) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d.snapMu.Lock()
		at, err := d.lastSnapAt, d.lastSnapErr
		d.snapMu.Unlock()
		if !at.IsZero() {
			if err != nil {
				t.Fatalf("restore snapshot: %v", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("restore snapshot did not finish")
}
