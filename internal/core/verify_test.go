package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tempFile(t *testing.T, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHoleAtStartIsNotTrusted(t *testing.T) {
	data := make([]byte, 1024)
	data[512] = 1
	if got := trustedDone(tempFile(t, data), 0, 1024, false); got != 0 {
		t.Fatalf("got %d", got)
	}
}

func TestZipHeaderRequiredWhenAsked(t *testing.T) {
	if got := trustedDone(tempFile(t, []byte{0, 1, 2, 3, 4, 5, 6, 7}), 0, 8, true); got != 0 {
		t.Fatalf("got %d", got)
	}
}

func TestRealDataIsTrusted(t *testing.T) {
	data := []byte(strings.Repeat("\x07", 1024))
	copy(data, "PK\x03\x04")
	if got := trustedDone(tempFile(t, data), 0, 1024, true); got != 1024 {
		t.Fatalf("got %d", got)
	}
}

func TestMissingPartFileIsZero(t *testing.T) {
	if got := trustedDone(filepath.Join(t.TempDir(), "nope"), 0, 99, false); got != 0 {
		t.Fatalf("got %d", got)
	}
}

func TestFinishedZipNeedsHeaderAndEOCD(t *testing.T) {
	data := make([]byte, 128)
	copy(data, "PK\x03\x04")
	copy(data[120:], "PK\x05\x06")
	if err := verifyFinished(tempFile(t, data), 128, "a.zip"); err != nil {
		t.Fatal(err)
	}
}

func TestFinishedZipRejectsZeroHeader(t *testing.T) {
	data := make([]byte, 128)
	copy(data[120:], "PK\x05\x06")
	if verifyFinished(tempFile(t, data), 128, "a.zip") == nil {
		t.Fatal("zero header accepted")
	}
}

func TestFinishedZipRejectsMissingEOCD(t *testing.T) {
	data := []byte(strings.Repeat("\x01", 128))
	copy(data, "PK\x03\x04")
	if verifyFinished(tempFile(t, data), 128, "a.zip") == nil {
		t.Fatal("missing EOCD accepted")
	}
}

func TestNonZipZeroHeaderRejected(t *testing.T) {
	if verifyFinished(tempFile(t, []byte{0, 0, 0, 0, 1, 2, 3, 4}), 8, "a.bin") == nil {
		t.Fatal("zero header accepted")
	}
}

func TestNonZipWithDataOK(t *testing.T) {
	if err := verifyFinished(tempFile(t, []byte("not a zip but real bytes")), 10, "a.bin"); err != nil {
		t.Fatal(err)
	}
}

func TestSHA256MatchesKnownValue(t *testing.T) {
	p := tempFile(t, []byte("abc"))
	if err := VerifySHA256(p, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"); err != nil {
		t.Fatal(err)
	}
	if VerifySHA256(p, strings.Repeat("0", 64)) == nil {
		t.Fatal("wrong digest accepted")
	}
}

func TestAtomicWriteReplacesExistingWithoutIntermediateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	os.WriteFile(path, []byte("old"), 0o644)
	if err := AtomicWrite(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Fatalf("got %q", b)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("leftover files: %v", entries)
	}
}

func TestConcatFailureKeepsExistingDestination(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "output.bin")
	first := filepath.Join(dir, "one")
	os.WriteFile(dest, []byte("sentinel"), 0o644)
	os.WriteFile(first, []byte("first"), 0o644)
	if _, err := ConcatFiles([]string{first, filepath.Join(dir, "missing")}, dest, nil); err == nil {
		t.Fatal("expected error")
	}
	if b, _ := os.ReadFile(dest); string(b) != "sentinel" {
		t.Fatalf("destination changed: %q", b)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("leftover temp file: %v", entries)
	}
}

func TestConcatPublishesCompleteOrderedOutput(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "output.bin")
	a, b := filepath.Join(dir, "one"), filepath.Join(dir, "two")
	os.WriteFile(a, []byte("first"), 0o644)
	os.WriteFile(b, []byte("second"), 0o644)
	n, err := ConcatFiles([]string{a, b}, dest, nil)
	if err != nil || n != 11 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "firstsecond" {
		t.Fatalf("got %q", got)
	}
}

func TestParseContentRange(t *testing.T) {
	cases := map[string]uint64{"bytes 0-0/12345": 12345, "bytes 0-499/500": 500}
	for in, want := range cases {
		if got, ok := parseContentRangeTotal(in); !ok || got != want {
			t.Errorf("%q -> %d,%v", in, got, ok)
		}
	}
	if _, ok := parseContentRangeTotal("bytes 0-0/*"); ok {
		t.Error("unknown total accepted")
	}
}

func TestSettingsFallBackAndRoundTrip(t *testing.T) {
	def := DefaultSettings()
	for _, junk := range []string{"", "{", "not json", "[1]"} {
		if got := MergeSettingsJSON([]byte(junk)); got.Connections != def.Connections || got.MaxConcurrent != def.MaxConcurrent {
			t.Errorf("%q did not fall back", junk)
		}
	}
	if s := MergeSettingsJSON([]byte(`{"language":"En","future":1}`)); s.Language != LanguageEn {
		t.Error("unknown fields must be ignored")
	}
	s := MergeSettingsJSON([]byte(`{"language":"Zh","connections":32,"max_concurrent":5,"download_limit_bps":1048576,"proxy_url":"socks5://127.0.0.1:1080"}`))
	if s.Connections != 32 || s.MaxConcurrent != 5 || s.DownloadLimitBps != 1<<20 || s.Proxy() != "socks5://127.0.0.1:1080" || !s.WatchClipboard {
		t.Fatalf("got %+v", s)
	}
}

func TestLanguageFromLocaleTag(t *testing.T) {
	cases := map[string]Language{"zh_CN.UTF-8": LanguageZh, "zh-Hans": LanguageZh, "en_US.UTF-8": LanguageEn, "": LanguageEn, "ZH": LanguageZh}
	for in, want := range cases {
		if got := LanguageFromLocaleTag(in); got != want {
			t.Errorf("%q -> %v", in, got)
		}
	}
}
