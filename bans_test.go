package main

import (
	"errors"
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
	addTestBan(t, b, "Pop Smoke - Dior (Official Audio)", "goYgHnsQdtY")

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
	addTestBan(t, b, "Pop Smoke - Dior (Official Audio)", "goYgHnsQdtY")
	if _, added, err := b.add("Pop Smoke - Dior (Official Audio)", "goYgHnsQdtY"); added || err != nil {
		t.Fatalf("duplicate add: added = %t, err = %v", added, err)
	}

	re := newBanList(path)
	if got := len(re.all()); got != 1 {
		t.Fatalf("persisted %d bans, want 1", got)
	}
	if m := re.match("Pop Smoke - Dior", ""); m == nil {
		t.Fatal("reload lost the ban")
	}
	if _, ok, err := re.remove(1); !ok || err != nil {
		t.Fatalf("remove(1): removed = %t, err = %v", ok, err)
	}
	if len(newBanList(path).all()) != 0 {
		t.Fatal("removal did not persist")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("bans file missing: %v", err)
	}
	if len(newBanList(path+".bak").all()) != 1 {
		t.Fatal("backup did not retain the previous ban list")
	}
}

func addTestBan(t *testing.T, list *banList, title, id string) {
	t.Helper()
	if _, added, err := list.add(title, id); !added || err != nil {
		t.Fatalf("add(%q, %q): added = %t, err = %v", title, id, added, err)
	}
}

func blockedBanPath(t *testing.T) string {
	t.Helper()
	parent := filepath.Join(t.TempDir(), "bans.json")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	// A directory as the target fails the rename regardless of permissions.
	path := filepath.Join(parent, "x")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBanRejectsEmptyPatternAndID(t *testing.T) {
	b := newBanList(filepath.Join(t.TempDir(), "bans.json"))
	if _, added, err := b.add("", ""); added || !errors.Is(err, errNothingToBan) {
		t.Fatalf("add empty ban: added = %t, err = %v", added, err)
	}
	if got := b.all(); len(got) != 0 {
		t.Fatalf("ban list changed: %+v", got)
	}
}

func TestBanPersistErrorSurfaced(t *testing.T) {
	b := newBanList(blockedBanPath(t))
	if _, added, err := b.add("Dior", ""); !added || err == nil {
		t.Fatalf("add with failed write: added = %t, err = %v", added, err)
	}
	if got := b.all(); len(got) != 1 || got[0].Pattern != "dior" {
		t.Fatalf("in-memory ban list: %+v", got)
	}
	if got := newBanList(b.path).all(); len(got) != 0 {
		t.Fatalf("ban unexpectedly survived restart: %+v", got)
	}
	files, err := os.ReadDir(filepath.Dir(b.path))
	if err != nil || len(files) != 1 {
		t.Fatalf("directory after failed rename: %v, %v", files, err)
	}
	if _, added, err := b.add("Dior", ""); added || err == nil {
		t.Fatalf("retry with failed write: added = %t, err = %v", added, err)
	}
	if err := os.Remove(b.path); err != nil {
		t.Fatal(err)
	}
	if _, added, err := b.add("Dior", ""); added || err != nil {
		t.Fatalf("retry after fixing destination: added = %t, err = %v", added, err)
	}
	if len(newBanList(b.path).all()) != 1 {
		t.Fatal("retried ban was lost on restart")
	}
}

func TestBanRemovePersistErrorSurfaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bans.json")
	b := newBanList(path)
	addTestBan(t, b, "Dior", "")
	b.path = blockedBanPath(t)
	if removed, ok, err := b.remove(1); !ok || err == nil || removed.Pattern != "dior" {
		t.Fatalf("remove with failed write: removed = %+v, ok = %t, err = %v", removed, ok, err)
	}
	if len(b.all()) != 0 {
		t.Fatal("ban still enforced after removal")
	}
	if len(newBanList(path).all()) != 1 {
		t.Fatal("ban removal unexpectedly survived restart")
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
