package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestStressCrashRecoveryKill9MidPlay(t *testing.T) {
	for _, mode := range []string{"paused", "playing"} {
		t.Run(mode, func(t *testing.T) { runStressProcess(t, mode) })
	}
}

func TestStressConcurrentAddRmSkipStateRestore(t *testing.T) {
	runStressProcess(t, "concurrent")
}

// Run the scenario and its in-process daemon in a dedicated test process.
// daemon.Run owns an accept loop and background workers with no shutdown API.
func runStressProcess(t *testing.T, scenario string) {
	t.Helper()
	// Keep inherited defaults scratch-only even after the child's t.Setenv cleanup.
	rigEnv(t)
	liveGuard(t)
	t.Setenv("DJGO_STRESS_CASE", scenario)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestStressProcess$", "-test.timeout=90s", "-test.v")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stress process: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

func TestStressProcess(t *testing.T) {
	switch scenario := os.Getenv("DJGO_STRESS_CASE"); scenario {
	case "paused", "playing":
		stressCrashRecovery(t, scenario == "paused")
	case "concurrent":
		stressConcurrentCommands(t)
	case "":
		t.Skip("helper for the stress scenarios")
	default:
		t.Fatalf("unknown stress scenario %q", scenario)
	}
}

func startStressRig(t *testing.T) (*daemon, *exec.Cmd) {
	t.Helper()
	rigEnv(t)
	liveGuard(t)
	cmd := exec.Command("mpv", "--no-config", "--no-video", "--idle=yes", "--keep-open=yes",
		"--ao=null", "--pause", "--ytdl=no", "--really-quiet", "--input-ipc-server="+mpvSock())
	log, err := os.Create(mpvLogPath())
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	waitRigSocket(t, mpvSock(), mpvLogPath())
	d := &daemon{sock: mpvSock(), ctl: ctlSock()}
	runErr := make(chan error, 1)
	go func() { runErr <- d.Run() }()
	waitRigSocket(t, ctlSock(), daemonLogPath())
	select {
	case err := <-runErr:
		t.Fatalf("scratch daemon exited: %v", err)
	default:
	}
	return d, cmd
}

func stressCall(t *testing.T, cmd string, args ...string) string {
	t.Helper()
	out, err := controlCall(ctlSock(), cmd, args, 50*time.Second)
	if err != nil {
		t.Fatalf("%s %q: %v (%s)", cmd, args, err, out)
	}
	return out
}

func stressIPC(t *testing.T) *ipcClient {
	t.Helper()
	c, err := dialIPC(mpvSock())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// Keep the daemon's cold launch on the scratch audio rig. The wrapper records
// ownership so cleanup also works when startup fails before IPC is reachable.
func guardStressRestart(t *testing.T) func(int) {
	t.Helper()
	liveGuard(t)
	mpv, err := exec.LookPath("mpv")
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(mpvSock())
	pidPath := filepath.Join(dir, "restart.pid")
	t.Setenv("DJGO_STRESS_MPV", mpv)
	t.Setenv("DJGO_STRESS_PIDFILE", pidPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	wrapper := "#!" + sh + `
printf '%s\n' "$$" > "$DJGO_STRESS_PIDFILE" || exit 1
exec "$DJGO_STRESS_MPV" --no-config --ao=null --pause --ytdl=no "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "mpv"), []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}
	readPID := func() (int, error) {
		raw, err := os.ReadFile(pidPath)
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	var process *os.Process
	t.Cleanup(func() {
		if process == nil {
			pid, err := readPID()
			if err != nil || pid <= 0 {
				return
			}
			process, err = os.FindProcess(pid)
			if err != nil {
				t.Errorf("find scratch restart PID %d: %v", pid, err)
				return
			}
		}
		defer process.Release()
		// If startup failed, the daemon may have already reaped its child.
		// Check that the PID still belongs to the launch for this socket.
		cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", process.Pid))
		if errors.Is(err, os.ErrNotExist) || (err == nil && len(cmdline) == 0) {
			return
		}
		if err != nil || !slices.Contains(strings.Split(string(cmdline), "\x00"), "--input-ipc-server="+mpvSock()) {
			t.Errorf("cannot verify ownership of scratch restart PID %d: %v", process.Pid, err)
			return
		}
		if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill scratch restart PID %d: %v", process.Pid, err)
		}
		// startMPV calls Wait. Let it finish reaping before this test exits.
		if _, err := pollRestore(5*time.Second, func(context.Context) (bool, error) {
			err := process.Signal(syscall.Signal(0))
			return errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH), nil
		}); err != nil {
			t.Errorf("scratch restart PID %d did not exit: %v", process.Pid, err)
		}
	})
	return func(pid int) {
		t.Helper()
		ownedPID, err := readPID()
		if err != nil || pid <= 0 || pid != ownedPID {
			t.Fatalf("scratch IPC PID %d, wrapper PID %d (%v)", pid, ownedPID, err)
		}
		process, err = os.FindProcess(pid)
		if err != nil {
			t.Fatalf("find scratch restart PID %d: %v", pid, err)
		}
	}
}

func stressTrackURLs(tracks []Track) []string {
	urls := make([]string, 0, len(tracks))
	for _, track := range tracks {
		urls = append(urls, track.URL)
	}
	return urls
}

func stressQueueURLs(queue []queueItem) []string {
	urls := make([]string, 0, len(queue))
	for _, item := range queue {
		urls = append(urls, item.URL)
	}
	return urls
}

func waitStressSnapshot(t *testing.T, urls []string, pos int, paused bool, minOffset float64) Snapshot {
	t.Helper()
	var snap Snapshot
	var readErr error
	if _, err := pollRestore(5*time.Second, func(context.Context) (bool, error) {
		snap, readErr = loadSnapshot(stateFile())
		return readErr == nil && snap.Version == snapshotVersion && !snap.SavedAt.IsZero() &&
			snap.Pos == pos && snap.Paused == paused && snap.TimePos >= minOffset &&
			slices.Equal(stressTrackURLs(snap.Tracks), urls), nil
	}); err != nil {
		t.Fatalf("snapshot did not match queue %q, pos %d, pause %t, offset >= %.2f: %+v (read: %v)",
			urls, pos, paused, minOffset, snap, readErr)
	}
	return snap
}

func stressCrashRecovery(t *testing.T, paused bool) {
	_, mpv := startStressRig(t)
	original := stressIPC(t)
	tracks := restoreAudio(t, 4)
	urls := stressTrackURLs(tracks)
	for _, track := range tracks {
		stressCall(t, "append", track.URL)
	}
	const pos, offset = 1, 3.5
	stressCall(t, "pos", "2")
	waitBanRigTrack(t, original, urls[pos])
	banRigCall(t, original, "set_property", "time-pos", offset)
	if paused {
		stressCall(t, "pause")
	} else {
		stressCall(t, "play")
	}
	autosave := filepath.Join(playlistDir(), ".autosave.m3u")
	stressCall(t, "save", autosave)
	snap := waitStressSnapshot(t, urls, pos, paused, offset-0.15)
	savedTracks, err := loadM3U(autosave)
	if err != nil || !slices.Equal(stressTrackURLs(savedTracks), urls) {
		t.Fatalf("autosave: got %v (%v), want %v", savedTracks, err, urls)
	}
	ownRestart := guardStressRestart(t)
	pid := mpv.Process.Pid
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill scratch mpv %d: %v", pid, err)
	}
	var exit *exec.ExitError
	if err := mpv.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("wait for SIGKILL of scratch mpv %d: %v", pid, err)
	}
	if info, err := os.Lstat(mpvSock()); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("SIGKILL did not leave a stale scratch socket: %v (%v)", info, err)
	}
	out := stressCall(t, "restore")
	restoredAt := time.Now()
	restarted := stressIPC(t)
	ctx, cancel := ctxTimeout(5 * time.Second)
	defer cancel()
	newPID, err := restarted.PropInt(ctx, "pid")
	if err != nil || newPID == pid {
		t.Fatalf("restored mpv PID = %d (%v), killed PID = %d", newPID, err, pid)
	}
	ownRestart(newPID)
	waitBanRigTrack(t, restarted, urls[pos])
	got := decodeVerbJSON[daemonState](t, stressCall(t, "state"))
	if !got.OK || !got.QueueOK || !pointerIs(got.Count, len(urls)) ||
		!slices.Equal(stressQueueURLs(got.Queue), urls) || !pointerIs(got.Now.Pos, pos) ||
		!pointerIs(got.Now.Paused, paused) || got.Queue[pos].EntryID == nil ||
		!pointerIs(got.Now.EntryID, *got.Queue[pos].EntryID) {
		t.Fatalf("state after %q = %+v, want queue %v, current %s at %d, paused %t",
			out, got, urls, urls[pos], pos, paused)
	}
	maxAdvance := 0.15
	if !paused {
		maxAdvance += time.Since(restoredAt).Seconds()
	}
	if got.Now.TimePos == nil || *got.Now.TimePos < snap.TimePos-0.15 ||
		*got.Now.TimePos > snap.TimePos+maxAdvance {
		t.Fatalf("state after %q = %+v, want restored offset near %.2f", out, got, snap.TimePos)
	}
}

func stressConcurrentCommands(t *testing.T) {
	d, _ := startStressRig(t)
	tracks := restoreAudio(t, 10)
	for _, track := range tracks {
		stressCall(t, "append", track.URL)
	}
	stressCall(t, "pos", "2")
	initial := decodeVerbJSON[daemonState](t, stressCall(t, "state"))
	waitStressSnapshot(t, stressTrackURLs(tracks), 1, true, 0)

	const rounds = 8
	workers := []struct {
		cmd   string
		args  []string
		calls int
	}{
		{"append", []string{tracks[0].URL}, rounds},
		{"rm", []string{"4"}, rounds},
		{"skip", nil, rounds},
		{"prev", nil, rounds},
		{"pos", []string{"2"}, rounds},
		{"shuffle", nil, rounds},
		{"save", []string{filepath.Join(playlistDir(), "stress.m3u"), "--overwrite"}, rounds},
		{"state", nil, 2 * rounds},
		{"restore", nil, 1},
	}
	socket := ctlSock()
	start := make(chan struct{})
	results := make(chan error, len(workers))
	// The state worker owns this until all workers have reported completion.
	lastObservedRev := initial.Rev
	for _, worker := range workers {
		worker := worker
		go func() {
			<-start
			for i := 0; i < worker.calls; i++ {
				out, err := controlCall(socket, worker.cmd, worker.args, 25*time.Second)
				if err != nil && !stressCommandConflict(worker.cmd, err) {
					results <- fmt.Errorf("%s call %d: %w (%s)", worker.cmd, i+1, err, out)
					return
				}
				if worker.cmd == "state" {
					var state daemonState
					if err := json.Unmarshal([]byte(out), &state); err != nil {
						results <- fmt.Errorf("state call %d returned invalid JSON %q: %w", i+1, out, err)
						return
					}
					if !state.OK || !state.QueueOK || state.Queue == nil || state.Rev < lastObservedRev {
						results <- fmt.Errorf("state call %d after rev %d: %+v", i+1, lastObservedRev, state)
						return
					}
					lastObservedRev = state.Rev
				}
			}
			results <- nil
		}()
	}
	close(start)
	timeout := time.NewTimer(35 * time.Second)
	defer timeout.Stop()
	for range workers {
		select {
		case err := <-results:
			if err != nil {
				t.Error(err)
			}
		case <-timeout.C:
			t.Fatal("concurrent commands did not finish in 35 seconds")
		}
	}
	if t.Failed() {
		return
	}

	stressCall(t, "pos", "2")
	stressCall(t, "pause")
	final := decodeVerbJSON[daemonState](t, stressCall(t, "state"))
	if !final.OK || !final.QueueOK || final.Rev <= initial.Rev || final.Rev < lastObservedRev || len(final.Queue) < 2 ||
		!pointerIs(final.Count, len(final.Queue)) || !pointerIs(final.Now.Pos, 1) ||
		!pointerIs(final.Now.Paused, true) {
		t.Fatalf("invalid final state after initial rev %d and observed rev %d: %+v", initial.Rev, lastObservedRev, final)
	}
	urls := stressQueueURLs(final.Queue)
	waitStressSnapshot(t, urls, 1, true, 0)
	stressCall(t, "restore")
	restored := decodeVerbJSON[daemonState](t, stressCall(t, "state"))
	if !restored.OK || !restored.QueueOK || restored.Rev <= final.Rev ||
		!slices.Equal(stressQueueURLs(restored.Queue), urls) || !pointerIs(restored.Now.Pos, 1) ||
		!pointerIs(restored.Now.Paused, true) {
		t.Fatalf("restore changed the final queue or playback state: before %+v, after %+v", final, restored)
	}

	waitStressSnapshot(t, urls, 1, true, 0)
	// Hold the daemon lock for the scan so a live autosave cannot be mistaken
	// for an abandoned temp file. The lock acquisition is part of the timeout.
	if _, err := pollRestore(5*time.Second, func(context.Context) (bool, error) {
		if !d.mu.TryLock() {
			return false, nil
		}
		defer d.mu.Unlock()
		return true, filepath.WalkDir(filepath.Dir(stateFile()), func(path string, entry fs.DirEntry, err error) error {
			if err == nil && strings.HasSuffix(entry.Name(), ".tmp") {
				return fmt.Errorf("leftover temp file: %s", path)
			}
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
}

func stressCommandConflict(cmd string, err error) bool {
	msg := err.Error()
	switch cmd {
	case "rm":
		return msg == "cannot remove the currently playing track" || msg == "no track #4"
	case "pos":
		return strings.HasPrefix(msg, "jumped: position ") &&
			(strings.Contains(msg, errJumpTargetMoved.Error()) || strings.Contains(msg, errJumpTimeout.Error()))
	case "restore":
		return strings.HasPrefix(msg, "verify restore position #") &&
			(strings.Contains(msg, errJumpTargetMoved.Error()) || strings.Contains(msg, errJumpTimeout.Error()))
	default:
		return false
	}
}
