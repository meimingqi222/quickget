package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultNameFromMagnetDn(t *testing.T) {
	if got := DefaultBTFilename("magnet:?xt=urn:btih:abc&dn=Ubuntu%2024.04"); got != "Ubuntu 24.04" {
		t.Fatalf("got %q", got)
	}
	if got := DefaultBTFilename("magnet:?xt=urn:btih:abcdef0123456789"); got != "BT" {
		t.Fatalf("got %q", got)
	}
}

func TestNameFromSingleAndMultiFiles(t *testing.T) {
	if n, _ := nameFromFiles([]TaskFile{{Path: "movie.mkv"}}); n != "movie.mkv" {
		t.Fatalf("got %q", n)
	}
	if n, _ := nameFromFiles([]TaskFile{{Path: "Album/a.flac"}, {Path: "Album/b.flac"}}); n != "Album" {
		t.Fatalf("got %q", n)
	}
	if _, ok := nameFromFiles([]TaskFile{{Path: "a/x"}, {Path: "b/y"}}); ok {
		t.Fatal("mixed roots must not produce a name")
	}
}

func TestSettleRenamesPlaceholderFolder(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "BT")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "a.bin"), []byte("ok"), 0o644)
	got := settleBtFolder(src, "Ubuntu 24.04")
	if got != filepath.Join(root, "Ubuntu 24.04") || !exists(filepath.Join(got, "a.bin")) || exists(src) {
		t.Fatalf("got %s", got)
	}
}

func TestSettleKeepsMatchingName(t *testing.T) {
	src := filepath.Join(t.TempDir(), "Album")
	os.MkdirAll(src, 0o755)
	if got := settleBtFolder(src, "Album"); got != src {
		t.Fatalf("got %s", got)
	}
}

func TestPrepareUsesRealNameWithoutCreatingPlaceholder(t *testing.T) {
	root := t.TempDir()
	placeholder := filepath.Join(root, "BT")
	got := prepareBtFolder(placeholder, "Ubuntu 24.04")
	if got != filepath.Join(root, "Ubuntu 24.04") || exists(placeholder) || exists(got) {
		t.Fatalf("got %s", got)
	}
}

func TestPrepareRenamesExistingPlaceholder(t *testing.T) {
	root := t.TempDir()
	placeholder := filepath.Join(root, "BT")
	os.MkdirAll(placeholder, 0o755)
	os.WriteFile(filepath.Join(placeholder, "part.bin"), []byte("x"), 0o644)
	got := prepareBtFolder(placeholder, "Album")
	if got != filepath.Join(root, "Album") || !exists(filepath.Join(got, "part.bin")) || exists(placeholder) {
		t.Fatalf("got %s", got)
	}
}

func TestPickNamePrefersMetaOverPlaceholderDest(t *testing.T) {
	dest := filepath.Join(tmpRoot(), "BT")
	if got := pickTorrentName("Ubuntu 24.04", nil, dest); got != "Ubuntu 24.04" {
		t.Fatalf("got %q", got)
	}
	if got := pickTorrentName("BT", nil, dest); got != "BT" {
		t.Fatalf("got %q", got)
	}
	if got := pickTorrentName("", []TaskFile{{Path: "movie.mkv"}}, dest); got != "movie.mkv" {
		t.Fatalf("got %q", got)
	}
}

func TestExtraTrackersAreUDP(t *testing.T) {
	if len(extraPublicTrackers) < 4 {
		t.Fatal("too few trackers")
	}
	for _, tr := range extraPublicTrackers {
		if !strings.HasPrefix(tr, "udp://") {
			t.Fatalf("non-udp tracker %s", tr)
		}
	}
}

func TestBTClientConfigRaisesPeerLimit(t *testing.T) {
	cfg := btClientConfig(0)
	if cfg.EstablishedConnsPerTorrent != btPeerLimit || cfg.NoDefaultPortForwarding || cfg.DisableUTP || cfg.Seed {
		t.Fatalf("got %+v", cfg)
	}
}
