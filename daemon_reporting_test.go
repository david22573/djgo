package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestFormatNowIdle(t *testing.T) {
	for _, tc := range []struct {
		name    string
		countOK bool
		want    string
	}{
		{name: "known count", countOK: true, want: "IDLE  no track loaded (queue: 17)"},
		{name: "unknown count", want: "IDLE  no track loaded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := formatNow(nowState{Pos: -1, PosOK: true, Count: 17, CountOK: tc.countOK})
			if err != nil || got != tc.want {
				t.Fatalf("formatNow = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestFormatNowPosUnavailable(t *testing.T) {
	got, err := formatNow(nowState{})
	if got != "" || err == nil || err.Error() != "mpv state unavailable: playlist-pos read failed" {
		t.Fatalf("formatNow = %q, %v, want an empty reply and a playlist-pos error", got, err)
	}
}

func TestFormatNowUnknownPause(t *testing.T) {
	got, err := formatNow(nowState{
		Pos: 2, PosOK: true, Count: 17, CountOK: true,
		Cur: 0, CurOK: true, Dur: 121, DurOK: true,
		Title: "Track", TitleOK: true,
	})
	const want = "UNKNOWN  [3/17]  0:00/2:01  Track"
	if err != nil || got != want {
		t.Fatalf("formatNow = %q, %v, want %q", got, err, want)
	}
}

func TestFormatNowMissingTimes(t *testing.T) {
	for _, tc := range []struct {
		name         string
		curOK, durOK bool
		want         string
	}{
		{name: "both missing", want: "--:--/--:--"},
		{name: "current missing", durOK: true, want: "--:--/2:01"},
		{name: "duration missing", curOK: true, want: "1:02/--:--"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := formatNow(nowState{PosOK: true, Cur: 62, CurOK: tc.curOK, Dur: 121, DurOK: tc.durOK})
			if err != nil || !strings.Contains(got, tc.want) {
				t.Fatalf("formatNow = %q, %v, want times %q", got, err, tc.want)
			}
		})
	}
}

func TestFormatNowCountUnknown(t *testing.T) {
	got, err := formatNow(nowState{Pos: 2, PosOK: true})
	const want = "UNKNOWN  [3/?]  --:--/--:--  (unknown)"
	if err != nil || got != want {
		t.Fatalf("formatNow = %q, %v, want %q", got, err, want)
	}
}

func TestNowNeverPrintsOverZeroCount(t *testing.T) {
	// Each bit represents one of the six read-success flags.
	const (
		posOK = 1 << iota
		countOK
		titleOK
		curOK
		durOK
		pausedOK
		flagCombinations
	)
	for _, count := range []int{0, 17} {
		for mask := 0; mask < flagCombinations; mask++ {
			t.Run(fmt.Sprintf("count=%d/flags=%06b", count, mask), func(t *testing.T) {
				s := nowState{
					Pos: 2, PosOK: mask&posOK != 0,
					Count: count, CountOK: mask&countOK != 0,
					Title: "Track", TitleOK: mask&titleOK != 0,
					Cur: 62, CurOK: mask&curOK != 0,
					Dur: 121, DurOK: mask&durOK != 0,
					Paused: true, PausedOK: mask&pausedOK != 0,
				}
				got, err := formatNow(s)
				if !s.PosOK {
					if got != "" || err == nil {
						t.Fatalf("formatNow = %q, %v with position unavailable", got, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if want := s.CountOK && s.Count == 0; strings.Contains(got, "/0]") != want {
					t.Errorf("formatNow = %q, want zero denominator: %t", got, want)
				}
			})
		}
	}
}

func TestListNoCurrentMarkerOnPosError(t *testing.T) {
	d := &daemon{}
	v := fakeMPV{"playlist-pos": errors.New("property unavailable")}
	got := d.listEntries(v, []playlistEntry{{Title: "Track one"}, {Title: "Track two"}})
	const want = "  1. Track one\n  2. Track two\n(current position unknown)"
	if got != want {
		t.Fatalf("list = %q, want %q", got, want)
	}
}

func TestListCurrentPosition(t *testing.T) {
	playlist := []playlistEntry{{Title: "Track one"}, {Title: "Track two"}}
	for _, tc := range []struct {
		name string
		pos  int
		pl   []playlistEntry
		want string
	}{
		{name: "current", pos: 1, pl: playlist, want: "  1. Track one\n▶ 2. Track two"},
		{name: "idle with queue", pos: -1, pl: playlist, want: "(idle)\n  1. Track one\n  2. Track two"},
		{name: "idle with empty queue", pos: -1, want: "(idle)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &daemon{}
			got := d.listEntries(fakeMPV{"playlist-pos": tc.pos}, tc.pl)
			if got != tc.want {
				t.Fatalf("list = %q, want %q", got, tc.want)
			}
		})
	}
}
