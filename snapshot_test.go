package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSaveSnapshotUniqueTempConcurrent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "queue.json")
	const writers = 32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(pos int) {
			defer wg.Done()
			<-start
			snap := Snapshot{
				Tracks: []Track{{URL: fmt.Sprintf("track-%d", pos), Title: strings.Repeat("x", 8192)}},
				Pos:    pos,
			}
			if err := saveSnapshot(path, snap); err != nil {
				t.Errorf("save snapshot %d: %v", pos, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	snap, err := loadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Pos < 0 || snap.Pos >= writers {
		t.Fatalf("snapshot position %d was never written", snap.Pos)
	}
	if len(snap.Tracks) != 1 || snap.Tracks[0].URL != fmt.Sprintf("track-%d", snap.Pos) || snap.Tracks[0].Title != strings.Repeat("x", 8192) {
		t.Fatal("snapshot contains incomplete or mismatched track data")
	}
	temps, err := filepath.Glob(filepath.Join(dir, ".snap-*.tmp"))
	if err != nil || len(temps) != 0 {
		t.Fatalf("temporary files: %v, glob error: %v", temps, err)
	}
}

func TestSaveSnapshotLeavesNoTempOnMarshalError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "queue.json")
	before := seedSnapshot(t, path, Snapshot{Pos: 7, TimePos: 23, Paused: true})
	if err := saveSnapshot(path, Snapshot{TimePos: math.NaN()}); err == nil {
		t.Fatal("saveSnapshot accepted NaN")
	}
	assertSnapshotBytes(t, path, before)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("unexpected files after marshal error: %v", entries)
	}
}

func TestMergePartialKeepsLastGoodOnPosError(t *testing.T) {
	prev := Snapshot{Tracks: []Track{{URL: "keep"}}, Pos: 7, TimePos: 23, Paused: true}
	want := Snapshot{Tracks: []Track{{URL: "keep"}}, Pos: 7, TimePos: 23, Paused: true}
	if _, err := mergePartial(&prev, snapRead{PosOK: false}); err == nil {
		t.Fatal("mergePartial accepted a failed position read")
	}
	if !reflect.DeepEqual(prev, want) {
		t.Fatalf("previous snapshot changed: %+v", prev)
	}
}

func TestMergePartialCarriesPausedOnError(t *testing.T) {
	prev := Snapshot{Paused: true}
	read := snapRead{PosOK: true, PausedOK: false}
	got, err := mergePartial(&prev, read)
	if err != nil || !got.Paused {
		t.Fatalf("mergePartial = %+v, %v, want paused", got, err)
	}
	if _, err := mergePartial(nil, read); err == nil {
		t.Fatal("mergePartial accepted a failed pause read without a previous snapshot")
	}
}

func TestMergePartialKeepsTimePosOnlyForSameTrack(t *testing.T) {
	tracks := []Track{{URL: "first"}, {URL: "second"}}
	prev := Snapshot{Tracks: tracks, Pos: 0, TimePos: 23}
	tests := []struct {
		name   string
		tracks []Track
		pos    int
		want   float64
	}{
		{"same track", tracks, 0, 23},
		{"different position", tracks, 1, 0},
		{"replaced track", []Track{{URL: "new"}}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			read := snapRead{Tracks: tt.tracks, Pos: tt.pos, PosOK: true, PausedOK: true}
			got, err := mergePartial(&prev, read)
			if err != nil || got.TimePos != tt.want {
				t.Fatalf("time position = %v, error = %v, want %v", got.TimePos, err, tt.want)
			}
		})
	}
}

func TestMergePartialRefusesEmptyQueue(t *testing.T) {
	prev := Snapshot{Tracks: []Track{{URL: "one"}, {URL: "two"}, {URL: "three"}, {URL: "four"}, {URL: "five"}}}
	read := snapRead{Pos: -1, PosOK: true, PausedOK: true}
	if _, err := mergePartial(&prev, read); err == nil || err.Error() != "refusing to persist empty queue" {
		t.Fatalf("unexpected empty queue error: %v", err)
	}
	read.AllowEmpty = true
	got, err := mergePartial(&prev, read)
	if err != nil || len(got.Tracks) != 0 || got.Pos != -1 {
		t.Fatalf("explicit empty snapshot = %+v, %v", got, err)
	}
}

func TestSnapshotSkipsWriteWhenMPVDies(t *testing.T) {
	rigEnv(t)
	sock, pid := startRig(t)
	c, err := dialIPC(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	before := seedSnapshot(t, stateFile(), Snapshot{
		Tracks: []Track{{URL: "keep"}}, TimePos: 23, Paused: true,
	})
	d := &daemon{sock: sock, ipc: c}

	// The scratch player is idle. Its empty queue must preserve a snapshot
	// left on disk by a previous daemon even before the connection closes.
	d.snapshotWith(c)
	assertSnapshotBytes(t, stateFile(), before)
	if d.lastSnapErr == nil || d.lastSnapErr.Error() != "refusing to persist empty queue" {
		t.Fatalf("unexpected empty queue result: %v", d.lastSnapErr)
	}

	proc, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Release()
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("IPC connection did not close after killing scratch mpv")
	}
	d.snapshotWith(c)
	assertSnapshotBytes(t, stateFile(), before)
}

func TestSnapshotReportsPersistenceErrors(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	c := snapshotTestIPC(t, map[string]any{
		"playlist": []playlistEntry{{Filename: "track"}}, "playlist-pos": 0,
		"pause": true, "time-pos": 23, "pid": 42,
	})
	d := &daemon{ipc: c}
	assertStatus := func(want string) {
		t.Helper()
		out, err := d.status()
		if err != nil || !strings.Contains(out, "\nlast snapshot: ") || !strings.Contains(out, want) {
			t.Fatalf("status = %q, %v, want snapshot line containing %q", out, err, want)
		}
	}

	// A directory in place of the target forces a failure after the temp
	// file was written. The failure must reach status and clean up the temp.
	if err := os.Mkdir(stateFile(), 0o755); err != nil {
		t.Fatal(err)
	}
	d.snapshotWith(c)
	assertStatus("(FAILED: save snapshot:")
	if err := os.Remove(stateFile()); err != nil {
		t.Fatal(err)
	}
	before := seedSnapshot(t, stateFile(), Snapshot{Tracks: []Track{{URL: "keep"}}, Paused: true})

	autosave := filepath.Join(playlistDir(), ".autosave.m3u")
	if err := os.MkdirAll(autosave, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := d.saveQuiet(autosave); err == nil {
		t.Fatal("saveQuiet did not return the playlist write error")
	}
	assertStatus("(FAILED: save autosave playlist:")
	assertSnapshotBytes(t, stateFile(), before)
	for _, dir := range []string{filepath.Dir(stateFile()), playlistDir()} {
		temps, err := filepath.Glob(filepath.Join(dir, "*.tmp"))
		if err != nil || len(temps) != 0 {
			t.Fatalf("temporary files after failed rename: %v, glob error: %v", temps, err)
		}
	}

	if err := os.Remove(autosave); err != nil {
		t.Fatal(err)
	}
	if err := d.saveQuiet(autosave); err != nil {
		t.Fatal(err)
	}
	assertStatus("(ok)")
}

func TestSnapshotRejectsMissingPosition(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	c := snapshotTestIPC(t, map[string]any{
		"playlist": []playlistEntry{{Filename: "track"}}, "playlist-pos": nil,
		"pause": false, "time-pos": 0,
	})
	before := seedSnapshot(t, stateFile(), Snapshot{Tracks: []Track{{URL: "keep"}}, Pos: 7, Paused: true})
	d := &daemon{ipc: c}
	d.snapshotWith(c)
	assertSnapshotBytes(t, stateFile(), before)
	if d.lastSnapErr == nil || !strings.Contains(d.lastSnapErr.Error(), "playlist-pos") {
		t.Fatalf("unexpected position read result: %v", d.lastSnapErr)
	}
}

func seedSnapshot(t *testing.T, path string, snap Snapshot) []byte {
	t.Helper()
	if err := saveSnapshot(path, snap); err != nil {
		t.Fatal(err)
	}
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return buf
}

func assertSnapshotBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("snapshot bytes changed\ngot  %s\nwant %s", got, want)
	}
}

func snapshotTestIPC(t *testing.T, props map[string]any) *ipcClient {
	t.Helper()
	conn, peer := net.Pipe()
	c := &ipcClient{conn: conn, closed: make(chan struct{}), pending: make(map[uint64]chan ipcReply)}
	go c.readLoop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dec, enc := json.NewDecoder(peer), json.NewEncoder(peer)
		for {
			var req struct {
				Command   []string `json:"command"`
				RequestID uint64   `json:"request_id"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			value, ok := props[req.Command[1]]
			status := "success"
			if !ok {
				status = "property unavailable"
			}
			if err := enc.Encode(map[string]any{"request_id": req.RequestID, "data": value, "error": status}); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		c.Close()
		peer.Close()
		<-done
	})
	return c
}
