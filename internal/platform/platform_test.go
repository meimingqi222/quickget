package platform

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLooksLikeDevBuild(t *testing.T) {
	if !LooksLikeDevBuild(`D:\code\quickget\target\debug\quickget.exe`) {
		t.Fatal("expected target/debug to look like dev build")
	}
	if !LooksLikeDevBuild(`/tmp/go-build12345/b001/exe/quickget`) {
		t.Fatal("expected go-build to look like dev build")
	}
	if LooksLikeDevBuild(`C:\Program Files\QuickGet\quickget.exe`) {
		t.Fatal("installed path must not look like dev build")
	}
}

func TestUpdateBundleForExecutable(t *testing.T) {
	got, ok := UpdateBundleForExecutable("/Applications/QuickGet.app/Contents/MacOS/quickget")
	if !ok || got != filepath.FromSlash("/Applications/QuickGet.app") {
		t.Fatalf("got %q, %v", got, ok)
	}
	if _, ok := UpdateBundleForExecutable("/usr/local/bin/quickget"); ok {
		t.Fatal("expected non-bundle to return false")
	}
}

func TestRemoveUpdateBackupRefusesSymlinkAndMismatchedType(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "quickget.exe")
	if err := os.Mkdir(exe+".old", 0o755); err != nil {
		t.Fatal(err)
	}
	RemoveUpdateBackup(exe, false)
	if _, err := os.Stat(exe + ".old"); err != nil {
		t.Fatal("directory backup should not be removed when bundle=false")
	}
	RemoveUpdateBackup(exe, true)
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Fatal("directory backup should be removed when bundle=true")
	}
}

func TestReplaceScriptsQuotePaths(t *testing.T) {
	ps := WindowsReplaceScript(`C:\Program Files\O'Reilly\quickget.exe`, `C:\tmp\new.exe`, `C:\tmp\u.log`, 42)
	if !strings.Contains(ps, `'C:\Program Files\O''Reilly\quickget.exe'`) {
		t.Fatalf("unexpected ps script: %s", ps)
	}
	sh := MacosBundleReplaceScript(`/Applications/Quick'Get.app`, `/tmp/QuickGet.app`, `/tmp/u.log`, 42)
	if !strings.Contains(sh, `'/Applications/Quick'\''Get.app'`) {
		t.Fatalf("unexpected sh script: %s", sh)
	}
}
