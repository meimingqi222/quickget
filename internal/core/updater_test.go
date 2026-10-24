package core

import (
	"archive/zip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSemverComparison(t *testing.T) {
	if !IsVersionNewer("0.2.0", "0.1.0") || !IsVersionNewer("v0.1.1", "0.1.0") || !IsVersionNewer("1.0.0", "0.9.9") {
		t.Fatal("expected newer versions to return true")
	}
	if IsVersionNewer("0.1.0", "0.1.0") || IsVersionNewer("0.1.0", "0.2.0") {
		t.Fatal("expected equal/older versions to return false")
	}
}

func TestParseChecksumSidecar(t *testing.T) {
	text := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2  quickget.zip\n"
	got, ok := ParseChecksumSidecar(text)
	if !ok || got != "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2" {
		t.Fatalf("got %q, %v", got, ok)
	}
}

func testRelease(tag string, assets ...string) GithubRelease {
	body := "notes"
	out := GithubRelease{
		TagName: tag,
		HTMLURL: "https://example/rel",
		Body:    &body,
	}
	for _, name := range assets {
		out.Assets = append(out.Assets, GithubAsset{
			Name:               name,
			BrowserDownloadURL: "https://dl.example/" + name,
			Size:               1,
		})
	}
	return out
}

func TestMacFallbackNeverCrossesArchitecture(t *testing.T) {
	both := testRelease(
		"v9.0.0",
		"quickget-macos-aarch64.zip",
		"quickget-macos-aarch64.zip.sha256",
		"quickget-macos-x86_64.zip",
		"quickget-macos-x86_64.zip.sha256",
	)
	for _, tc := range []struct {
		target UpdateTarget
		want   string
	}{
		{MacosX86_64, "quickget-macos-x86_64.zip"},
		{MacosAarch64, "quickget-macos-aarch64.zip"},
	} {
		st, err := EvaluateRelease("0.1.0", &both, CandidateAssetNames(tc.target))
		if err != nil || st.Kind != UpdateAvailable || st.AssetName != tc.want {
			t.Fatalf("target=%v st=%+v err=%v", tc.target, st, err)
		}
	}
	armOnly := testRelease("v9.0.0", "quickget-macos-aarch64.zip", "quickget-macos-aarch64.zip.sha256")
	if _, err := EvaluateRelease("0.1.0", &armOnly, CandidateAssetNames(MacosX86_64)); err == nil || !strings.Contains(err.Error(), "缺少本平台安装包") {
		t.Fatalf("expected missing platform asset error, got %v", err)
	}
}

func TestWindowsPrefersNamedZipAndFallsBackToLegacyName(t *testing.T) {
	both := testRelease(
		"v9.0.0",
		"quickget.zip",
		"quickget.zip.sha256",
		"quickget-windows-x86_64.zip",
		"quickget-windows-x86_64.zip.sha256",
	)
	st, err := EvaluateRelease("0.1.0", &both, CandidateAssetNames(WindowsX64))
	if err != nil || st.AssetName != "quickget-windows-x86_64.zip" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	legacy := testRelease("v9.0.0", "quickget.zip", "quickget.zip.sha256")
	st, err = EvaluateRelease("0.1.0", &legacy, CandidateAssetNames(WindowsX64))
	if err != nil || st.AssetName != "quickget.zip" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func TestChecksumMustBeAListedReleaseAsset(t *testing.T) {
	missing := testRelease("v9.0.0", "quickget-windows-x86_64.zip")
	if _, err := EvaluateRelease("0.1.0", &missing, CandidateAssetNames(WindowsX64)); err == nil || err.Error() != "Release 里缺少校验文件 quickget-windows-x86_64.zip.sha256" {
		t.Fatalf("unexpected error: %v", err)
	}
	listed := testRelease("v9.0.0", "quickget-windows-x86_64.zip", "quickget-windows-x86_64.zip.sha256")
	listed.Assets[1].BrowserDownloadURL = "https://mirror.example/sum"
	st, err := EvaluateRelease("0.1.0", &listed, []string{"quickget-windows-x86_64.zip"})
	if err != nil || st.Kind != UpdateAvailable || st.ChecksumURL != "https://mirror.example/sum" || st.LatestVersion != "9.0.0" {
		t.Fatalf("st=%+v err=%v", st, err)
	}
	same := testRelease("v0.1.0")
	st, err = EvaluateRelease("0.1.0", &same, []string{"quickget.zip"})
	if err != nil || st.Kind != UpdateNotAvailable {
		t.Fatalf("st=%+v err=%v", st, err)
	}
}

func writeTestZip(t *testing.T, path string, files []string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("binary")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestExtractRejectsZipSlip(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "evil.zip")
	writeTestZip(t, zipPath, []string{"quickget.exe", "../escape.txt"})
	_, err := ExtractUpdateZip(zipPath, filepath.Join(dir, "cache"))
	if err == nil || !strings.Contains(err.Error(), "escape") {
		t.Fatalf("expected escape error, got %v", err)
	}
	if exists(filepath.Join(dir, "escape.txt")) {
		t.Fatal("escape.txt must not be created")
	}
}

func TestExtractFindsPlatformPayload(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "pack.zip")
	writeTestZip(t, zipPath, []string{
		"quickget.exe",
		"README.md",
		"QuickGet.app/Contents/Info.plist",
		"QuickGet.app/Contents/MacOS/quickget",
	})
	payload, err := ExtractUpdateZip(zipPath, filepath.Join(dir, "cache"))
	switch runtime.GOOS {
	case "windows":
		if err != nil || !strings.HasSuffix(payload, "quickget.exe") {
			t.Fatalf("payload=%q err=%v", payload, err)
		}
	case "darwin":
		if err != nil || !strings.HasSuffix(payload, "QuickGet.app") {
			t.Fatalf("payload=%q err=%v", payload, err)
		}
	default:
		if err == nil || err.Error() != "当前平台不支持自动更新" {
			t.Fatalf("err=%v", err)
		}
	}

	writeTestZip(t, zipPath, []string{"README.md"})
	_, err = ExtractUpdateZip(zipPath, filepath.Join(dir, "cache"))
	switch runtime.GOOS {
	case "windows":
		if err == nil || err.Error() != "解压目录中未找到 quickget.exe" {
			t.Fatalf("err=%v", err)
		}
	case "darwin":
		if err == nil || err.Error() != "解压目录中未找到 QuickGet.app" {
			t.Fatalf("err=%v", err)
		}
	default:
		if err == nil || err.Error() != "当前平台不支持自动更新" {
			t.Fatalf("err=%v", err)
		}
	}
}

func TestChecksumVerificationMessages(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.zip")
	if err := os.WriteFile(file, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	const abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if err := VerifyChecksum(file, abc+"  a.zip"); err != nil {
		t.Fatal(err)
	}
	if err := VerifyChecksum(file, "junk"); err == nil || err.Error() != "校验文件格式异常" {
		t.Fatalf("unexpected err: %v", err)
	}
	if !exists(file) {
		t.Fatal("malformed sidecar must keep download")
	}
	zero := strings.Repeat("0", 64)
	if err := VerifyChecksum(file, zero); err == nil || err.Error() != "SHA-256 校验不匹配（期望 "+zero+"，实际 "+abc+"）" {
		t.Fatalf("unexpected err: %v", err)
	}
	if exists(file) {
		t.Fatal("mismatched download must be removed")
	}
	if err := VerifyChecksum(file, abc); err == nil || !strings.HasPrefix(err.Error(), "计算 SHA-256 失败") {
		t.Fatalf("unexpected err: %v", err)
	}
}
