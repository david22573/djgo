package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const termuxTmp = "/data/data/com.termux/files/usr/tmp"

var rigPaths = []struct {
	env      string
	filename string
	path     func() string
}{
	{"DJ_MPV_SOCK", "mpv.sock", mpvSock},
	{"DJ_CTRL_SOCK", "ctl.sock", ctlSock},
	{"DJ_STATE", "queue.json", stateFile},
	{"DJ_PLAYLIST_DIR", "playlists", playlistDir},
	{"DJ_MPV_LOG", "mpv.log", mpvLogPath},
	{"DJ_DAEMON_LOG", "daemon.log", daemonLogPath},
}

func rigEnv(t *testing.T) {
	t.Helper()
	if err := checkRigPath(os.TempDir()); err != nil {
		t.Fatalf("unsafe temporary directory: %v", err)
	}
	dir := t.TempDir()
	for _, p := range rigPaths {
		t.Setenv(p.env, filepath.Join(dir, p.filename))
	}
}

func liveGuard(t *testing.T) {
	t.Helper()
	if err := checkRigPaths(); err != nil {
		t.Fatal(err)
	}
}

func checkRigPaths() error {
	for _, p := range rigPaths {
		if err := checkRigPath(p.path()); err != nil {
			return fmt.Errorf("%s: %w", p.env, err)
		}
	}
	return nil
}

// Walk symlinks one component at a time so even validating an alias to a
// production path never needs to access that path.
func checkRigPath(path string) error {
	sep := string(filepath.Separator)
	home := homeDir()
	protected := []string{
		termuxTmp, filepath.Join(home, ".dj"), filepath.Join(home, ".mpv"),
		filepath.Join(home, "djgo"), filepath.Join(home, "djui"),
	}
	check := func(candidate string) error {
		for _, dir := range protected {
			if candidate == dir || strings.HasPrefix(candidate, dir+sep) {
				return fmt.Errorf("refusing production path %q", candidate)
			}
		}
		return nil
	}

	if !filepath.IsAbs(path) {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		path = wd + sep + path
	}
	if err := check(filepath.Clean(path)); err != nil {
		return err
	}
	dir := sep
	remaining := strings.Split(path, sep)
	links := 0
	for len(remaining) > 0 {
		part := remaining[0]
		remaining = remaining[1:]
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(dir, part)
		if err := check(next); err != nil {
			return err
		}
		info, err := os.Lstat(next)
		if errors.Is(err, os.ErrNotExist) {
			dir = next
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			dir = next
			continue
		}
		links++
		if links > 40 {
			return fmt.Errorf("too many symlinks in %q", path)
		}
		target, err := os.Readlink(next)
		if err != nil {
			return err
		}
		if filepath.IsAbs(target) {
			dir = sep
		}
		remaining = append(strings.Split(target, sep), remaining...)
	}
	return nil
}

// startRig starts mpv with the paths installed by rigEnv.
func startRig(t *testing.T) (sockPath string, pid int) {
	t.Helper()
	if os.Getenv("DJGO_LIVE") != "1" {
		t.Skip("set DJGO_LIVE=1 to start scratch mpv")
	}
	liveGuard(t)
	sockPath = mpvSock()
	cmd := exec.Command("mpv", "--no-config", "--no-video", "--idle=yes", "--keep-open=yes", "--ao=null",
		"--pause", "--input-ipc-server="+sockPath, "--really-quiet")
	startRigProcess(t, cmd, mpvLogPath())
	waitRigSocket(t, sockPath, mpvLogPath())
	return sockPath, cmd.Process.Pid
}

func startRigDaemon(t *testing.T) string {
	t.Helper()
	if os.Getenv("DJGO_LIVE") != "1" {
		t.Skip("set DJGO_LIVE=1 to start a scratch daemon")
	}
	liveGuard(t)
	dir := t.TempDir()
	binary := filepath.Join(dir, "djgo")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build scratch daemon: %v\n%s", err, out)
	}
	cmd := exec.Command(binary, "daemon")
	// The daemon also keeps its title cache and ban list under HOME.
	cmd.Env = append(cmd.Environ(), "HOME="+dir)
	startRigProcess(t, cmd, daemonLogPath())
	sockPath := ctlSock()
	waitRigSocket(t, sockPath, daemonLogPath())
	return sockPath
}

func startRigProcess(t *testing.T, cmd *exec.Cmd, logPath string) {
	t.Helper()
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
}

func waitRigSocket(t *testing.T, path, logPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	log, _ := os.ReadFile(logPath)
	t.Fatalf("socket %s did not appear in time\n%s", path, log)
}

func TestSuiteCannotReachLiveSockets(t *testing.T) {
	rigEnv(t)
	liveGuard(t)

	t.Run("production defaults", func(t *testing.T) {
		t.Setenv("DJGO_LIVE", "")
		if err := os.Unsetenv("DJGO_LIVE"); err != nil {
			t.Fatal(err)
		}
		for _, p := range rigPaths {
			t.Setenv(p.env, "")
			if err := os.Unsetenv(p.env); err != nil {
				t.Fatal(err)
			}
		}
		home := homeDir()
		defaults := []struct{ path, want string }{
			{mpvSock(), filepath.Join(termuxTmp, "mpv.sock")},
			{ctlSock(), filepath.Join(home, ".dj", "djd.sock")},
			{stateFile(), filepath.Join(home, ".dj", "queue.json")},
		}
		for _, p := range defaults {
			if p.path != p.want {
				t.Errorf("default path = %q, want %q", p.path, p.want)
			}
			if err := checkRigPath(p.path); err == nil {
				t.Errorf("guard accepted production default %q", p.path)
			}
		}
		if err := checkRigPaths(); err == nil {
			t.Error("guard accepted the production environment")
		}
	})

	t.Run("symlink to production", func(t *testing.T) {
		alias := filepath.Join(filepath.Dir(ctlSock()), "production")
		if err := os.Symlink(termuxTmp, alias); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DJ_STATE", filepath.Join(alias, "queue.json"))
		if err := checkRigPaths(); err == nil {
			t.Error("guard accepted a state path through a symlink to production")
		}
	})
}
