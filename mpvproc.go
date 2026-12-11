package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// socketAlive dials the mpv IPC socket: a connect succeeds only if mpv holds it.
func socketAlive(sock string) bool {
	return probeMPVSocket(context.Background(), sock) == nil
}

func probeMPVSocket(ctx context.Context, sock string) error {
	dialer := net.Dialer{Timeout: 400 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "unix", sock)
	if err == nil {
		conn.Close()
	}
	return err
}

// clearStaleSock must run with the daemon's lifeMu held.
func clearStaleSock(sock string) error {
	info, err := os.Lstat(sock)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = probeMPVSocket(context.Background(), sock)
	switch {
	case err == nil:
		return errAlreadyRunning
	case errors.Is(err, os.ErrNotExist):
		return nil
	case !errors.Is(err, syscall.ECONNREFUSED):
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("mpv socket path %s is not a socket", sock)
	}
	current, err := os.Lstat(sock)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) {
		return errAlreadyRunning
	}
	if err := os.Remove(sock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// startMPV launches mpv detached, then waits for its IPC socket with lifeMu held.
func startMPV(sock, playlist string) (int, error) {
	if err := clearStaleSock(sock); err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(mpvLogPath()), 0o755); err != nil {
		return 0, err
	}
	logf, err := os.OpenFile(mpvLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, err
	}
	defer logf.Close()

	args := []string{
		"--no-video", "--idle=yes", "--keep-open=yes",
		"--ytdl-format=bestaudio",
		"--input-ipc-server=" + sock,
	}
	if playlist != "" {
		args = append(args, "--playlist="+playlist)
	}
	cmd := exec.Command("mpv", args...)
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }() // reap so the daemon doesn't grow zombies

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if socketAlive(sock) {
			return pid, nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return pid, errTimeout
}
