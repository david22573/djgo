package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type jumpPollView struct {
	fakeMPV
	polls int
}

func (v *jumpPollView) PropInt(ctx context.Context, name string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	v.polls++
	if v.polls == 1 {
		return 0, nil
	}
	return v.fakeMPV.PropInt(ctx, name)
}

func TestVerifyJumpSucceeds(t *testing.T) {
	v := &jumpPollView{fakeMPV: fakeMPV{
		"playlist-pos": 1,
		"playlist":     `[{"filename":"first"},{"filename":"target"}]`,
	}}
	actual, err := verifyJump(v, jumpTarget{Idx: 1, File: "target"}, time.Second)
	if err != nil || actual != 1 || v.polls != 2 {
		t.Fatalf("verifyJump = (%d, %v) after %d polls, want position 1 after two polls", actual, err, v.polls)
	}
}

func TestVerifyJumpTimesOut(t *testing.T) {
	v := fakeMPV{"playlist-pos": 2}
	actual, err := verifyJump(v, jumpTarget{Idx: 1, File: "target"}, 60*time.Millisecond)
	if !errors.Is(err, errJumpTimeout) || actual != 2 {
		t.Fatalf("verifyJump = (%d, %v), want position 2 and errJumpTimeout", actual, err)
	}
}

func TestVerifyJumpDetectsWrongEntry(t *testing.T) {
	v := fakeMPV{"playlist-pos": 1, "playlist": `[{"filename":"first"},{"filename":"replacement"}]`}
	actual, err := verifyJump(v, jumpTarget{Idx: 1, File: "target"}, time.Second)
	if !errors.Is(err, errJumpTargetMoved) || actual != 1 {
		t.Fatalf("verifyJump = (%d, %v), want position 1 and errJumpTargetMoved", actual, err)
	}
}

func TestJumpReplyNeverClaimsUnverifiedMove(t *testing.T) {
	rigEnv(t)
	liveGuard(t)
	t.Run("pinned position", func(t *testing.T) {
		d := &daemon{ipc: pinnedJumpIPC(t, 0, 1)}
		out, err := d.jump("2")
		if strings.Contains(out, "jumped to #2") || err == nil || !strings.Contains(err.Error(), "position is #1, expected #2") {
			t.Fatalf("jump = (%q, %v), want an error naming actual position #1 and expected #2", out, err)
		}
	})
	t.Run("missing position", func(t *testing.T) {
		d := &daemon{ipc: pinnedJumpIPC(t, nil, 0)}
		out, err := d.jump("1")
		if out != "" || err == nil || !strings.Contains(err.Error(), "position unavailable, expected #1") {
			t.Fatalf("jump = (%q, %v), want an error for an unavailable position", out, err)
		}
	})
	t.Run("verified position", func(t *testing.T) {
		d := &daemon{ipc: pinnedJumpIPC(t, 1, 1)}
		out, err := d.jump("2")
		if out != "jumped to #2: Target track" || err != nil {
			t.Fatalf("jump = (%q, %v), want the verified track's title", out, err)
		}
	})
}

// pinnedJumpIPC accepts the position change and reports the supplied position.
func pinnedJumpIPC(t *testing.T, actual any, want int) *ipcClient {
	t.Helper()
	conn, peer := net.Pipe()
	c := &ipcClient{conn: conn, closed: make(chan struct{}), pending: make(map[uint64]chan ipcReply)}
	props := map[string]any{
		"playlist":     []playlistEntry{{Filename: "first"}, {Filename: "target", Title: "Target track"}},
		"playlist-pos": actual,
		"pause":        true,
		"time-pos":     0,
	}
	go c.readLoop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		dec, enc := json.NewDecoder(peer), json.NewEncoder(peer)
		for {
			var req struct {
				Command   []any  `json:"command"`
				RequestID uint64 `json:"request_id"`
			}
			if err := dec.Decode(&req); err != nil {
				return
			}
			status := "success"
			var value any
			switch req.Command[0] {
			case "get_property":
				value = props[req.Command[1].(string)]
			case "set_property":
				if req.Command[1] != "playlist-pos" || req.Command[2] != float64(want) {
					status = "unexpected property change"
				}
			default:
				status = "unexpected command"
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

func startLifecycleRig(t *testing.T) int {
	t.Helper()
	liveGuard(t)
	sock, logPath := mpvSock(), mpvLogPath()
	cmd := exec.Command("mpv", "--no-config", "--no-video", "--idle=yes", "--keep-open=yes", "--ao=null",
		"--pause", "--input-ipc-server="+sock, "--msg-level=all=v", "--load-scripts=no", "--osc=no",
		"--load-console=no", "--load-select=no", "--load-stats-overlay=no", "--load-auto-profiles=no")
	startRigProcess(t, cmd, logPath)
	// Starting the real player can take longer on an emulated race-test host.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if socketAlive(sock) {
			return cmd.Process.Pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	log, _ := os.ReadFile(logPath)
	t.Fatalf("scratch mpv did not listen on %s\n%s", sock, log)
	return 0
}

func TestStopDoesNotUnlinkNewInstance(t *testing.T) {
	rigEnv(t)
	sock := mpvSock()
	startLifecycleRig(t)
	d := &daemon{sock: sock, ctl: ctlSock()}

	d.mu.Lock()
	if err := d.connect(); err != nil {
		d.mu.Unlock()
		t.Fatal(err)
	}
	firstGen := d.gen
	rep, after := d.stopBegin(17)
	stoppedGen := d.gen
	d.mu.Unlock()
	if firstGen == 0 || stoppedGen != firstGen+1 || after == nil {
		t.Fatalf("stopBegin changed generation %d to %d, reply %+v, continuation present %t", firstGen, stoppedGen, rep, after != nil)
	}

	deadline := time.Now().Add(5 * time.Second)
	for socketAlive(sock) {
		if time.Now().After(deadline) {
			t.Fatal("first scratch mpv did not quit")
		}
		time.Sleep(20 * time.Millisecond)
	}
	func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.lifeMu.Lock()
		defer d.lifeMu.Unlock()
		if err := clearStaleSock(sock); err != nil {
			t.Fatal(err)
		}
		d.bumpGen(startLifecycleRig(t))
	}()
	if !socketAlive(sock) {
		t.Fatal("replacement scratch mpv was unreachable before the continuation")
	}

	rep = after(rep)
	if !socketAlive(sock) {
		t.Fatal("old stop continuation unlinked the replacement socket")
	}
	if rep.ID != 17 || rep.Out != "" || rep.Err != "stop superseded by a newer mpv" {
		t.Fatalf("stop reply = %+v, want superseded error", rep)
	}
}
