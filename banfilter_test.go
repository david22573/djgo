package main

import (
	"slices"
	"testing"
)

func TestFilterBannedTracksContract(t *testing.T) {
	a, b, c, d, e := Track{URL: "a"}, Track{URL: "b"}, Track{URL: "c"}, Track{URL: "d"}, Track{URL: "e"}
	orig := []Track{a, b, c, d, e}
	for _, tc := range []struct {
		name string
		bans map[string]bool
		pos  int
		keep []Track
		want int
	}{
		{"surviving current track", map[string]bool{"a": true, "d": true}, 2, []Track{b, c, e}, 1},
		{"current track removed", map[string]bool{"b": true, "c": true, "d": true}, 2, []Track{a, e}, 1},
		{"only previous track survives", map[string]bool{"d": true, "e": true}, 4, []Track{a, b, c}, 2},
		{"no tracks removed", nil, 2, orig, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := slices.Clone(orig)
			keep, pos := filterBannedTracks(input, tc.pos, func(track Track) bool { return tc.bans[track.URL] })
			if !slices.Equal(keep, tc.keep) || pos != tc.want {
				t.Fatalf("filter = (%v, %d), want (%v, %d)", keep, pos, tc.keep, tc.want)
			}
			if !slices.Equal(input, orig) {
				t.Fatalf("filter changed the original tracks: %v", input)
			}
		})
	}
}

func TestFilterBannedTracksAllBanned(t *testing.T) {
	keep, pos := filterBannedTracks([]Track{{URL: "a"}, {URL: "b"}}, 1, func(Track) bool { return true })
	if len(keep) != 0 || pos != -1 {
		t.Fatalf("filter = (%v, %d), want no tracks and position -1", keep, pos)
	}
}
