package core

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNormalizeHTTPAndBareHost(t *testing.T) {
	cases := map[string]string{
		"https://example.com/a.zip": "https://example.com/a.zip",
		"example.com/a.zip":         "https://example.com/a.zip",
		`  "ftp://h/x"  `:           "ftp://h/x",
	}
	for in, want := range cases {
		if got, ok := NormalizeURL(in); !ok || got != want {
			t.Errorf("NormalizeURL(%q)=%q,%v want %q", in, got, ok, want)
		}
	}
	if _, ok := NormalizeURL("just some words"); ok {
		t.Error("plain words must not be a URL")
	}
}

func TestDetectProtocols(t *testing.T) {
	cases := map[string]Protocol{
		"https://x.com/a.bin":              ProtocolHTTP,
		"ftp://h/a":                        ProtocolFTP,
		"https://cdn.example/play.m3u8":    ProtocolHLS,
		"magnet:?xt=urn:btih:abc":          ProtocolMagnet,
		"https://ex.com/a.torrent":         ProtocolMagnet,
		"https://ex.com/a.torrent?token=1": ProtocolMagnet,
		`C:\Downloads\ubuntu.torrent`:      ProtocolMagnet,
	}
	for in, want := range cases {
		if got := DetectProtocol(in); got != want {
			t.Errorf("DetectProtocol(%q)=%v want %v", in, got, want)
		}
	}
}

func TestFilenameFromMagnetUsesDn(t *testing.T) {
	cases := map[string]string{
		"magnet:?xt=urn:btih:abcdef0123456789&dn=Ubuntu%2024.04": "Ubuntu 24.04",
		"magnet:?xt=urn:btih:abcdef0123456789&dn=Foo+Bar":        "Foo Bar",
		"magnet:?xt=urn:btih:abcdef0123456789":                   "BT",
	}
	for in, want := range cases {
		if got := FilenameFromMagnet(in); got != want {
			t.Errorf("FilenameFromMagnet(%q)=%q want %q", in, got, want)
		}
	}
	if !IsBtPlaceholder("BT") || !IsBtPlaceholder("magnet-abcdef01") || IsBtPlaceholder("Ubuntu 24.04") {
		t.Error("placeholder detection wrong")
	}
}

func TestMagnetIdentityIsInfohash(t *testing.T) {
	a := "magnet:?xt=urn:btih:ABCDEF&dn=one&tr=http://t"
	b := "magnet:?xt=urn:btih:abcdef&dn=two"
	if URLIdentity(a) != URLIdentity(b) || URLIdentity(a) != "magnet:urn:btih:abcdef" {
		t.Fatalf("got %q %q", URLIdentity(a), URLIdentity(b))
	}
}

func TestFilenameFromURLDecodes(t *testing.T) {
	if got := FilenameFromURL("https://ex.com/files/%E4%B8%AD%E6%96%87.zip"); got != "中文.zip" {
		t.Errorf("got %q", got)
	}
	if got := FilenameFromURL("https://ex.com/a/b/c.tar.gz"); got != "c.tar.gz" {
		t.Errorf("got %q", got)
	}
	if got := FilenameFromURL("https://ex.com/"); got != "download.bin" {
		t.Errorf("got %q", got)
	}
}

func TestDispositionRFC5987(t *testing.T) {
	h := `attachment; filename="fallback.bin"; filename*=UTF-8''%E6%B5%8B%E8%AF%95.bin`
	if got, ok := FilenameFromDisposition(h); !ok || got != "测试.bin" {
		t.Fatalf("got %q", got)
	}
}

func TestUniquePathReservedAvoidsPartCollisions(t *testing.T) {
	dir := t.TempDir()
	reserved := map[string]bool{}
	first, _ := UniquePathReserved(dir, "report", reserved)
	second, _ := UniquePathReserved(dir, "report.part", reserved)
	if first != "report" || second == "report.part" {
		t.Fatalf("first=%q second=%q", first, second)
	}
	if PathReservationKey(dir, second) == PathReservationKey(dir, first+".part") {
		t.Fatalf("second output collides with first temp file: %q", second)
	}
}

func TestUniquePathReservedRenamesBlockedShareFolder(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "资料"), []byte("local"), 0o644); err != nil {
		t.Fatal(err)
	}
	reserved := map[string]bool{}
	name, _ := UniquePathReserved(dir, "资料/a.zip", reserved)
	if name != "资料 (1)/a.zip" {
		t.Fatalf("blocked share folder mapped to %q", name)
	}
}

func TestUniquePathKeepsVersionDotInFolderName(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "Ubuntu 24.04"), 0o755)
	if name, _ := UniquePath(dir, "Ubuntu 24.04"); name != "Ubuntu 24.04 (1)" {
		t.Errorf("got %q", name)
	}
	if name, _ := UniquePath(dir, "a.zip"); name != "a.zip" {
		t.Errorf("got %q", name)
	}
	os.WriteFile(filepath.Join(dir, "a.zip"), []byte("x"), 0o644)
	if name, _ := UniquePath(dir, "a.zip"); name != "a (1).zip" {
		t.Errorf("got %q", name)
	}
}

func TestExtractMultipleLines(t *testing.T) {
	v := ExtractURLs("https://a.com/1\nftp://b.com/2\nmagnet:?xt=urn:btih:abc\nnot a url\n")
	if len(v) != 3 || v[2][:7] != "magnet:" {
		t.Fatalf("got %v", v)
	}
}

func TestURLIdentityStripsQuery(t *testing.T) {
	a := URLIdentity("https://bjdl.gscloud.cn/sources/download/447/a.SAFE?sid=abc&uid=1")
	if a != "https://bjdl.gscloud.cn/sources/download/447/a.SAFE" {
		t.Fatalf("got %q", a)
	}
	if URLIdentity("https://bjdl.gscloud.cn/sources/download/447/a.SAFE?sid=zzz") != URLIdentity("https://bjdl.gscloud.cn/sources/download/447/a.SAFE?sid=yyy&uid=2") {
		t.Fatal("identity must ignore query")
	}
}

func TestSanitizeFilename(t *testing.T) {
	if got := SanitizeFilename(` ..a/b\c:d*e?f"g<h>i|j.. `); got != "a_b_c_d_e_f_g_h_i_j" {
		t.Fatalf("got %q", got)
	}
}

func TestFileStemMatchesRust(t *testing.T) {
	cases := map[string]string{"a.tar.gz": "a.tar", ".bashrc": ".bashrc", "noext": "noext"}
	for in, want := range cases {
		if got := fileStem(in); got != want {
			t.Errorf("fileStem(%q)=%q want %q", in, got, want)
		}
	}
	if runtime.GOOS == "windows" && !looksLikeTorrentPath(`C:\x\y.torrent`) {
		t.Error("windows torrent path not detected")
	}
}
