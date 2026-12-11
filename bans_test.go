package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNormalizeTitle(t *testing.T) {
	cases := map[string]string{
		"Pop Smoke - Dior (Official Audio)":                                            "pop smoke - dior",
		"21 Savage - Bank Account (Official Audio)":                                    "21 savage - bank account",
		"Kendrick Lamar - King Kunta":                                                  "kendrick lamar - king kunta",
		"Rich Gang - Lifestyle (Official Music Video) ft. Young Thug, Rich Homie Quan": "rich gang - lifestyle ft. young thug, rich homie quan",
		"Kodak Black - Calling My Spirit [Official Video]":                             "kodak black - calling my spirit",
		"Travis Scott - FE!N ft. Playboi Carti":                                        "travis scott - fe!n ft. playboi carti",
	}
	for in, want := range cases {
		if got := normalizeTitle(in); got != want {
			t.Errorf("normalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBanMatchByTitleAndID(t *testing.T) {
	b := newBanList(filepath.Join(t.TempDir(), "bans.json"))
	b.add("Pop Smoke - Dior (Official Audio)", "goYgHnsQdtY")

	if m := b.match("Pop Smoke - Dior (Official Audio)", "https://www.youtube.com/watch?v=goYgHnsQdtY"); m == nil {
		t.Fatal("identical title+id did not match")
	}
	// a different upload of the same song must still be refused
	if m := b.match("Pop Smoke - Dior", "https://www.youtube.com/watch?v=AAAAAAA1111"); m == nil {
		t.Fatal("bare title did not match a banned pattern")
	}
	// unrelated tracks must not be caught
	if m := b.match("21 Savage - Bank Account (Official Audio)", "https://www.youtube.com/watch?v=xyz123ABC_-"); m != nil {
		t.Fatalf("false positive: %+v", *m)
	}
	// the pinned id alone is enough even with an unknown title
	if m := b.match("", "https://www.youtube.com/watch?v=goYgHnsQdtY"); m == nil {
		t.Fatal("id-only match failed")
	}
}

func TestBanPersistAndUnban(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bans.json")
	b := newBanList(path)
	b.add("Pop Smoke - Dior (Official Audio)", "goYgHnsQdtY")
	b.add("Pop Smoke - Dior (Official Audio)", "goYgHnsQdtY") // idempotent

	re := newBanList(path)
	if got := len(re.all()); got != 1 {
		t.Fatalf("persisted %d bans, want 1", got)
	}
	if m := re.match("Pop Smoke - Dior", ""); m == nil {
		t.Fatal("reload lost the ban")
	}
	if _, ok := re.remove(1); !ok {
		t.Fatal("remove(1) failed")
	}
	if len(newBanList(path).all()) != 0 {
		t.Fatal("removal did not persist")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("bans file missing: %v", err)
	}
}

func TestVideoIDFromURL(t *testing.T) {
	cases := map[string]string{
		"https://www.youtube.com/watch?v=goYgHnsQdtY":      "goYgHnsQdtY",
		"https://www.youtube.com/watch?v=goYgHnsQdtY&t=30": "goYgHnsQdtY",
		"https://youtu.be/goYgHnsQdtY":                     "goYgHnsQdtY",
		"https://youtu.be/goYgHnsQdtY?si=abc":              "goYgHnsQdtY",
		"https://www.youtube.com/shorts/goYgHnsQdtY":       "goYgHnsQdtY",
		"not a url": "",
	}
	for in, want := range cases {
		if got := videoIDFromURL(in); got != want {
			t.Errorf("videoIDFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}
