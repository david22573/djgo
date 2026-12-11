package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

// Track is one queue entry as persisted in the snapshot.
type Track struct {
	URL   string  `json:"url"`
	Title string  `json:"title"`
	Secs  float64 `json:"secs,omitempty"`
}

// Snapshot is the whole player state the daemon can restore after a kill.
type Snapshot struct {
	Version int       `json:"version"`
	Tracks  []Track   `json:"tracks"`
	Pos     int       `json:"pos"`
	TimePos float64   `json:"time_pos,omitempty"` // seconds into the current track
	Paused  bool      `json:"paused"`
	SavedAt time.Time `json:"saved_at"`
}

type snapRead struct {
	Tracks     []Track
	Pos        int
	PosOK      bool
	TimePos    float64
	TimePosOK  bool
	Paused     bool
	PausedOK   bool
	AllowEmpty bool
}

func mergePartial(prev *Snapshot, r snapRead) (Snapshot, error) {
	if !r.PosOK {
		return Snapshot{}, errors.New("playlist position unavailable")
	}
	if len(r.Tracks) == 0 && prev != nil && len(prev.Tracks) > 0 && !r.AllowEmpty {
		return Snapshot{}, errors.New("refusing to persist empty queue")
	}
	s := Snapshot{Tracks: r.Tracks, Pos: r.Pos, Paused: r.Paused}
	if !r.PausedOK {
		if prev == nil {
			return Snapshot{}, errors.New("pause state unavailable")
		}
		s.Paused = prev.Paused
	}
	if r.TimePosOK {
		s.TimePos = r.TimePos
	} else if prev != nil && prev.Pos == r.Pos {
		pos := r.Pos
		// Replacing the queue can put a different track at the same index.
		if pos < 0 || pos >= len(prev.Tracks) || pos >= len(r.Tracks) || prev.Tracks[pos].URL == r.Tracks[pos].URL {
			s.TimePos = prev.TimePos
		}
	}
	return s, nil
}

const snapshotVersion = 1

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return os.Getenv("HOME")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func mpvSock() string { return envOr("DJ_MPV_SOCK", "/data/data/com.termux/files/usr/tmp/mpv.sock") }
func ctlSock() string {
	return envOr("DJ_CTRL_SOCK", filepath.Join(homeDir(), ".dj", "djd.sock"))
}
func stateFile() string { return envOr("DJ_STATE", filepath.Join(homeDir(), ".dj", "queue.json")) }
func playlistDir() string {
	return envOr("DJ_PLAYLIST_DIR", filepath.Join(homeDir(), "playlists"))
}
func mpvLogPath() string { return envOr("DJ_MPV_LOG", "/data/data/com.termux/files/usr/tmp/mpv.log") }
func daemonLogPath() string {
	return envOr("DJ_DAEMON_LOG", filepath.Join(homeDir(), ".dj", "daemon.log"))
}

// saveSnapshot writes atomically: temp file in the same dir, then rename.
func saveSnapshot(path string, s Snapshot) error {
	s.Version = snapshotVersion
	s.SavedAt = time.Now()
	buf, err := json.MarshalIndent(s, "", " ")
	if err != nil {
		return err
	}
	return writeAtomic(path, ".snap-*.tmp", func(f *os.File) error {
		_, err := f.Write(buf)
		return err
	})
}

func loadSnapshot(path string) (Snapshot, error) {
	var s Snapshot
	buf, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(buf, &s)
	return s, err
}

// writeM3U renders tracks as a playlist mpv can load with `loadlist`.
func writeM3U(path string, tracks []Track) error {
	return writeAtomic(path, ".m3u-*.tmp", func(f *os.File) error {
		return renderM3U(f, tracks, false)
	})
}

func renderM3U(f *os.File, tracks []Track, singleLine bool) error {
	if _, err := f.WriteString("#EXTM3U\n"); err != nil {
		return err
	}
	for _, t := range tracks {
		if t.Title != "" && t.Title != "unknown" {
			title := t.Title
			if singleLine {
				title = strings.NewReplacer("\n", " ", "\r", " ").Replace(title)
			}
			if _, err := f.WriteString("#EXTINF:-1," + title + "\n"); err != nil {
				return err
			}
		}
		if singleLine && strings.ContainsAny(t.URL, "\r\n") {
			return errors.New("playlist paths must fit on one line")
		}
		if _, err := f.WriteString(t.URL + "\n"); err != nil {
			return err
		}
	}
	return nil
}

func writeNamedM3U(path string, tracks []Track, overwrite bool) error {
	err := publishAtomic(path, ".m3u-*.tmp", func(f *os.File) error {
		return renderM3U(f, tracks, true)
	}, func(tmp string) error {
		if !overwrite {
			// Daemon saves are serialized. Recheck after writing the temp file.
			_, err := os.Lstat(path)
			if err == nil {
				return os.ErrExist
			}
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return os.Rename(tmp, path)
	})
	if err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	err = dir.Sync()
	if runtime.GOOS == "android" && errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

func stageRestoreM3U(dir string, tracks []Track) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".restore-*.m3u")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := errors.Join(renderM3U(f, tracks, false), f.Close()); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

func writeAtomic(path, pattern string, write func(*os.File) error) error {
	return publishAtomic(path, pattern, write, func(tmp string) error {
		return os.Rename(tmp, path)
	})
}

func publishAtomic(path, pattern string, write func(*os.File) error, publish func(string) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}()
	if err := write(f); err != nil {
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return publish(tmp)
}

// loadM3U reads back an #EXTINF playlist (written by writeM3U or by mpv's own
// autosave). Used as the restore() fallback when the json snapshot is gone.
func loadM3U(path string) ([]Track, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	tracks := make([]Track, 0, 64)
	pending := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXTINF:"):
			if _, after, ok := strings.Cut(line, ","); ok {
				pending = strings.TrimSpace(after)
			}
		case strings.HasPrefix(line, "#"):
			// other m3u directives (#EXTM3U, #PLAYLIST:) carry no entry data
		default:
			tracks = append(tracks, Track{URL: line, Title: pending})
			pending = ""
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return tracks, nil
}
