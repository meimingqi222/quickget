package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestInboxRoundTrips(t *testing.T) {
	dir := t.TempDir()
	sekey := "fakesekey"
	job := CaptureJob{
		URL:      "https://example.com/a.zip",
		Cookies:  "sid=1",
		Referer:  "https://example.com/",
		Filename: "a.zip",
		Netdisk: &NetdiskRequest{
			Provider: "baidu",
			ShareURL: "https://pan.baidu.com/s/abc",
			Fids:     []string{"123456789012345"},
			Sekey:    &sekey,
		},
	}
	if _, err := EnqueueCaptureIn(dir, job); err != nil {
		t.Fatal(err)
	}
	got := DrainCapturesIn(dir)
	if !reflect.DeepEqual(got, []CaptureJob{job}) {
		t.Fatalf("got %+v, want %+v", got, []CaptureJob{job})
	}
	if rest := DrainCapturesIn(dir); len(rest) != 0 {
		t.Fatalf("expected empty drain, got %+v", rest)
	}
}

func TestLegacyBaiduFieldStillDeserializes(t *testing.T) {
	text := `{"url":"https://pan.baidu.com/s/abc","baidu":{"share_url":"https://pan.baidu.com/s/abc","fids":["42"]}}`
	var job CaptureJob
	if err := json.Unmarshal([]byte(text), &job); err != nil {
		t.Fatal(err)
	}
	if job.Netdisk == nil || job.Netdisk.ShareURL != "https://pan.baidu.com/s/abc" || !slices.Equal(job.Netdisk.Fids, []string{"42"}) || job.Netdisk.Provider != "" {
		t.Fatalf("unexpected netdisk: %+v", job.Netdisk)
	}
}

func TestExclusiveLockBlocksSecond(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gui.lock")
	a := lockPath(path, false)
	if a == nil {
		t.Fatal("expected first lock to succeed")
	}
	if b := lockPath(path, false); b != nil {
		b.Close()
		a.Close()
		t.Fatal("expected second lock to be blocked")
	}
	a.Close()
	var unlocked *GUILock
	for range 20 {
		unlocked = lockPath(path, false)
		if unlocked != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if unlocked == nil {
		t.Fatal("expected lock to succeed after release")
	}
	unlocked.Close()
}

func TestConcurrentDrainTakesEachJobOnce(t *testing.T) {
	dir := t.TempDir()
	for i := range 8 {
		if _, err := EnqueueCaptureIn(dir, CaptureJob{URL: fmt.Sprintf("https://example.com/%d.zip", i)}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var all []string
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jobs := DrainCapturesIn(dir)
			mu.Lock()
			for _, j := range jobs {
				all = append(all, j.URL)
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	slices.Sort(all)
	if len(all) != 8 {
		t.Fatalf("got %d jobs: %v", len(all), all)
	}
	all = slices.Compact(all)
	if len(all) != 8 {
		t.Fatalf("duplicates in drained jobs: %v", all)
	}
	if rest := DrainCapturesIn(dir); len(rest) != 0 {
		t.Fatalf("leftover jobs: %v", rest)
	}
}

func TestManifestContainsStableExtensionIDAndStripsVerbatimPrefix(t *testing.T) {
	m := NativeHostManifest("/opt/quickget")
	if !strings.Contains(m, ExtensionID) || !strings.Contains(m, HostName) || !strings.Contains(m, "/opt/quickget") {
		t.Fatalf("unexpected manifest: %s", m)
	}
	winManifest := NativeHostManifest(`\\?\D:\code\quickget\target\debug\quickget.exe`)
	if strings.Contains(winManifest, `\\?\\`) {
		t.Fatalf("manifest must not contain verbatim prefix: %s", winManifest)
	}
	if !strings.Contains(winManifest, `D:\\code\\quickget`) {
		t.Fatalf("expected Windows path in manifest: %s", winManifest)
	}
	if got := SimplifyPath(`\\?\UNC\server\share\q.exe`); got != `\\server\share\q.exe` {
		t.Fatalf("got %q", got)
	}
	if got := SimplifyPath(`C:\plain\q.exe`); got != `C:\plain\q.exe` {
		t.Fatalf("got %q", got)
	}
}

func TestSpawnStampFreshness(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.spawn")
	if spawnStampFresh(missing, 2500) {
		t.Fatal("missing stamp must not be fresh")
	}
	stamp := filepath.Join(dir, "gui.spawn")
	if err := os.WriteFile(stamp, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !spawnStampFresh(stamp, 2500) {
		t.Fatal("new stamp must be fresh")
	}
	if spawnStampFresh(stamp, 0) {
		t.Fatal("zero quiet window must not be fresh")
	}
}

func TestOwnPIDIsAlive(t *testing.T) {
	if !PIDAlive(uint32(os.Getpid())) {
		t.Fatal("own PID should be alive")
	}
	const bogus = 0x5F00_0000
	if uint32(os.Getpid()) != bogus {
		_ = PIDAlive(bogus)
	}
}
