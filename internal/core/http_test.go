package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSplitCoversWholeFile(t *testing.T) {
	parts := splitRanges(1000, 4)
	var next, covered uint64
	for _, p := range parts {
		if p[0] != next {
			t.Fatalf("gap at %d: %v", next, parts)
		}
		covered += p[1] - p[0] + 1
		next = p[1] + 1
	}
	if covered != 1000 || parts[len(parts)-1][1] != 999 {
		t.Fatalf("got %v", parts)
	}
}

func TestSplitSmallFileOnePartPerByte(t *testing.T) {
	parts := splitRanges(10, 16)
	if len(parts) != 10 || parts[0] != [2]uint64{0, 0} || parts[9] != [2]uint64{9, 9} {
		t.Fatalf("got %v", parts)
	}
}

func TestSplitCappedKeepsPartsUnderLimit(t *testing.T) {
	const mb = 1024 * 1024
	parts := splitRangesCapped(10*mb, 4*mb)
	want := [][2]uint64{{0, 4*mb - 1}, {4 * mb, 8*mb - 1}, {8 * mb, 10*mb - 1}}
	if len(parts) != 3 {
		t.Fatalf("got %v", parts)
	}
	for i := range want {
		if parts[i] != want[i] {
			t.Fatalf("got %v", parts)
		}
	}
}

func TestInitialRangesOfferMultipleJobsPerWorker(t *testing.T) {
	parts := initialRanges(100*1024*1024, 16)
	if len(parts) <= 16 || parts[0][0] != 0 || parts[len(parts)-1][1] != 100*1024*1024-1 {
		t.Fatalf("got %d parts", len(parts))
	}
}

func TestStealSplitsUnreadTailInHalf(t *testing.T) {
	victim := newLivePart(0, 10_000_000-1, 0, true)
	pool := &partPool{parts: []*livePart{victim}}
	stolen := pool.stealFrom()
	if stolen == nil || len(pool.parts) != 2 {
		t.Fatal("should steal")
	}
	if stolen.start != 5_000_000 || stolen.end.Load() != 9_999_999 || victim.end.Load() != 4_999_999 {
		t.Fatalf("victim end %d stolen %d-%d", victim.end.Load(), stolen.start, stolen.end.Load())
	}
	if unread(victim) != 5_000_000 || unread(stolen) != 5_000_000 {
		t.Fatal("unread mismatch")
	}
}

func TestStealSkipsSmallRemainder(t *testing.T) {
	pool := &partPool{parts: []*livePart{newLivePart(0, 100, 0, true)}}
	if pool.stealFrom() != nil || len(pool.parts) != 1 {
		t.Fatal("must not steal tiny tail")
	}
}

func TestStealFromPartiallyWrittenPart(t *testing.T) {
	const mb = 1024 * 1024
	victim := newLivePart(0, 10*mb-1, mb, true)
	pool := &partPool{parts: []*livePart{victim}}
	stolen := pool.stealFrom()
	if stolen == nil || stolen.start <= mb || stolen.start >= 10*mb || victim.end.Load() >= stolen.start {
		t.Fatal("bad split")
	}
	if unread(victim)+unread(stolen) != 9*mb {
		t.Fatal("bytes lost in split")
	}
}

func TestTakeWorkClaimsIdleIncomplete(t *testing.T) {
	idle := newLivePart(0, 8*1024*1024-1, 0, false)
	pool := &partPool{parts: []*livePart{idle}}
	if got := pool.takeWork(); got != idle || !idle.busy.Load() {
		t.Fatal("idle part not claimed")
	}
}

func TestLoadResumeZerosOutHoles(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "a.zip")
	data := make([]byte, 200)
	data[100] = 7
	os.WriteFile(dest+".part", data, 0o644)
	meta := ResumeMeta{URL: "https://ex.com/a.zip?sid=1", Size: 200, ETag: `"x"`, Parts: []PartMeta{{0, 99, 100}, {100, 199, 100}}}
	b, _ := json.Marshal(meta)
	os.WriteFile(dest+".qg.json", b, 0o644)
	got, ok := loadResume(dest+".qg.json", dest+".part", "https://ex.com/a.zip?sid=2", 200, `"x"`, "a.zip")
	if !ok {
		t.Fatal("resume rejected")
	}
	if got.Parts[0].Done != 0 {
		t.Error("leading hole must not be trusted")
	}
	if got.Parts[1].Done == 0 {
		t.Error("real data must be kept")
	}
}

func TestThrottledResumeSaveDoesNotBuildMetadata(t *testing.T) {
	w := &resumeWriter{path: filepath.Join(t.TempDir(), "resume.json")}
	builds := 0
	build := func() ResumeMeta { builds++; return ResumeMeta{URL: "https://example.invalid", Size: 1} }
	if !w.saveWith(false, build) || builds != 1 {
		t.Fatal("first save must run")
	}
	if w.saveWith(false, build) || builds != 1 {
		t.Fatal("throttled save must not build")
	}
}

func TestRetargetKeepsPartPairTogether(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "download.bin")
	os.WriteFile(old+".part", []byte("x"), 0o644)
	os.WriteFile(old+".qg.json", []byte("{}"), 0o644)
	dest, part, meta := retargetDest(old, old+".part", old+".qg.json", "real.iso")
	if dest != filepath.Join(dir, "real.iso") || !exists(part) || !exists(meta) || exists(old+".part") {
		t.Fatalf("dest=%s part=%s meta=%s", dest, part, meta)
	}
}

func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i%251) + 1
	}
	return b
}

func rangeServer(t *testing.T, body []byte, acceptRanges bool, hits *atomic.Int64) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		if !acceptRanges {
			w.Write(body)
			return
		}
		http.ServeContent(w, r, "file.bin", time.Unix(0, 0), bytes.NewReader(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runHTTP(t *testing.T, url string, dir string, connections uint32, maxPart uint64) JobOutcome {
	t.Helper()
	task := NewTask(ProtocolHTTP, url, "file.bin", dir, connections, maxPart, "")
	return RunTask(&task, "quickget-test", NewLiveProgress(0, 0), NewControl(), NewLiveMeta(), NewDownloadLimiter(0), "")
}

func TestMultiRangeRoundTripsBytes(t *testing.T) {
	body := payload(5_000_000)
	var hits atomic.Int64
	srv := rangeServer(t, body, true, &hits)
	dir := t.TempDir()
	out := runHTTP(t, srv.URL+"/file.bin", dir, 8, 256*1024)
	if out.Kind != OutcomeCompleted {
		t.Fatalf("outcome %+v", out)
	}
	got, _ := os.ReadFile(out.Path)
	if !bytes.Equal(got, body) {
		t.Fatal("content mismatch")
	}
	if hits.Load() < 3 {
		t.Fatalf("expected several range requests, got %d", hits.Load())
	}
	if exists(out.Path+".part") || exists(out.Path+".qg.json") {
		t.Fatal("sidecars left behind")
	}
}

func TestSingleStreamWithoutRangeSupport(t *testing.T) {
	body := payload(300_000)
	srv := rangeServer(t, body, false, nil)
	out := runHTTP(t, srv.URL+"/file.bin", t.TempDir(), 8, 0)
	if out.Kind != OutcomeCompleted {
		t.Fatalf("outcome %+v", out)
	}
	if got, _ := os.ReadFile(out.Path); !bytes.Equal(got, body) {
		t.Fatal("content mismatch")
	}
}

func TestContentDispositionRenamesDestination(t *testing.T) {
	body := payload(10_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename*=UTF-8''%E6%B5%8B%E8%AF%95.bin`)
		http.ServeContent(w, r, "x", time.Unix(0, 0), bytes.NewReader(body))
	}))
	defer srv.Close()
	out := runHTTP(t, srv.URL+"/dl?id=1", t.TempDir(), 4, 0)
	if out.Kind != OutcomeCompleted || filepath.Base(out.Path) != "测试.bin" {
		t.Fatalf("outcome %+v", out)
	}
}

func TestHTTPErrorFails(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	out := runHTTP(t, srv.URL+"/missing.bin", t.TempDir(), 4, 0)
	if out.Kind != OutcomeFailed || !strings.Contains(out.Error, "404") {
		t.Fatalf("outcome %+v", out)
	}
}

func TestCancelStopsSlowDownloadPromptly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000000")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	task := NewTask(ProtocolHTTP, srv.URL+"/slow.bin", "slow.bin", t.TempDir(), 1, 0, "")
	ctrl := NewControl()
	done := make(chan JobOutcome, 1)
	go func() {
		done <- RunTask(&task, "ua", NewLiveProgress(0, 0), ctrl, NewLiveMeta(), NewDownloadLimiter(0), "")
	}()
	time.Sleep(300 * time.Millisecond)
	ctrl.Stop()
	select {
	case out := <-done:
		if out.Kind != OutcomeCancelled {
			t.Fatalf("outcome %+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not interrupt the transfer")
	}
}

func TestDirectURLRuleAppliesCustomUAAndSmallParts(t *testing.T) {
	const customUA = "CustomPanClient/1.0"
	const customPart = 4 * 1024 * 1024
	RegisterDirectURLRule("test-direct-rule", func(rawURL string) (string, uint64, bool) {
		if strings.Contains(rawURL, "customcdn=1") {
			return customUA, customPart, true
		}
		return "", 0, false
	})
	defer UnregisterDirectURLRule("test-direct-rule")

	var ua atomic.Value
	var maxSpan atomic.Int64
	body := payload(9 * 1024 * 1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua.Store(r.UserAgent())
		var a, b int64
		if n, _ := fmtSscanRange(r.Header.Get("Range"), &a, &b); n == 2 && b-a+1 > maxSpan.Load() {
			maxSpan.Store(b - a + 1)
		}
		http.ServeContent(w, r, "x", time.Unix(0, 0), bytes.NewReader(body))
	}))
	defer srv.Close()
	out := runHTTP(t, srv.URL+"/file/x?customcdn=1", t.TempDir(), 4, 0)
	if out.Kind != OutcomeCompleted {
		t.Fatalf("outcome %+v", out)
	}
	if ua.Load() != customUA {
		t.Fatalf("ua %v", ua.Load())
	}
	if maxSpan.Load() > customPart {
		t.Fatalf("range span %d exceeds 4MB", maxSpan.Load())
	}
}

func TestZeroLimitDoesNotThrottle(t *testing.T) {
	l := NewDownloadLimiter(0)
	if l.Acquire(100_000, NewControl()) != 100_000 || l.Acquire(maxGrant+1, NewControl()) != maxGrant {
		t.Fatal("unlimited acquire wrong")
	}
}

func TestInterruptedAcquireReturnsPromptly(t *testing.T) {
	l := NewDownloadLimiter(1)
	ctrl := NewControl()
	got := make(chan int, 1)
	go func() { got <- l.Acquire(1024, ctrl) }()
	time.Sleep(20 * time.Millisecond)
	ctrl.Stop()
	select {
	case n := <-got:
		if n != 0 {
			t.Fatalf("got %d", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("acquire did not return")
	}
}

func TestBudgetReleaseAndInterrupt(t *testing.T) {
	b := NewWorkerBudget(1)
	held := b.Acquire(NewControl())
	ctrl := NewControl()
	got := make(chan *WorkerPermit, 1)
	go func() { got <- b.Acquire(ctrl) }()
	time.Sleep(20 * time.Millisecond)
	ctrl.Stop()
	if p := <-got; p != nil {
		t.Fatal("interrupted wait must not get a permit")
	}
	held.Release()
	held.Release()
	if b.Acquire(NewControl()) == nil {
		t.Fatal("released slot not available")
	}
}

func TestInterruptibleWaitHonorsStop(t *testing.T) {
	ctrl := NewControl()
	go func() { time.Sleep(10 * time.Millisecond); ctrl.Stop() }()
	start := time.Now()
	if !WaitInterruptible(ctrl, 2*time.Second) || time.Since(start) > time.Second {
		t.Fatal("wait not interrupted")
	}
}

func fmtSscanRange(h string, a, b *int64) (int, error) { return fmt.Sscanf(h, "bytes=%d-%d", a, b) }
