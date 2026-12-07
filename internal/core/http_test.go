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

func TestRangeDownloadRetriesTruncatedResponseOnly(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusPartialContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var hits atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=0-1" {
					w.Header().Set("Content-Range", "bytes 0-1/8")
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write([]byte("ab"))
					return
				}
				hit := hits.Add(1)
				if status == http.StatusForbidden {
					w.WriteHeader(status)
					return
				}
				data := "abcdefgh"
				if hit == 1 {
					data = data[:3]
				} else {
					data = data[3:]
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(data))
			}))
			defer server.Close()
			dest := filepath.Join(t.TempDir(), "download.bin")
			outcome := DownloadHTTP(HTTPJob{
				URL: server.URL, Dest: dest, Part: dest + ".part", MetaPath: dest + ".qg.json",
				Connections: 1, Progress: NewLiveProgress(0, 0), Ctrl: NewControl(), Limiter: NewDownloadLimiter(0),
			})
			if status == http.StatusForbidden {
				if hits.Load() != 1 || outcome.Kind != OutcomeFailed || outcome.Error != "HTTP 403" {
					t.Fatalf("requests = %d, outcome = %+v", hits.Load(), outcome)
				}
			} else if hits.Load() != 2 || outcome.Kind != OutcomeCompleted {
				t.Fatalf("requests = %d, outcome = %+v", hits.Load(), outcome)
			}
		})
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

func TestLoadResumeAcceptsSameBaiduFIDAcrossCDNHosts(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "a.zip")
	data := make([]byte, 200)
	data[100] = 7
	os.WriteFile(dest+".part", data, 0o644)
	oldURL := "https://bjdd-ct11.baidupcs.com/file/aaa?fid=123&vuk=456&sign=old"
	meta := ResumeMeta{URL: oldURL, Size: 200, Parts: []PartMeta{{0, 99, 0}, {100, 199, 100}}}
	b, _ := json.Marshal(meta)
	os.WriteFile(dest+".qg.json", b, 0o644)
	newURL := "https://sh02ct.baidupcs.com/file/bbb?fid=123&vuk=456&sign=new"
	if _, ok := loadResume(dest+".qg.json", dest+".part", newURL, 200, "", "a.zip"); !ok {
		t.Fatal("same baidu fid across CDN hosts should resume")
	}
	differentFID := "https://sh02ct.baidupcs.com/file/bbb?fid=999&vuk=456&sign=new"
	if _, ok := loadResume(dest+".qg.json", dest+".part", differentFID, 200, "", "a.zip"); ok {
		t.Fatal("different baidu fid must not resume")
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

func TestHTTPClientCookiesExposesSessionJar(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "STOKEN", Value: "fresh", Path: "/"})
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	client, err := NewHTTPClient("quickget-test", "")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(Request{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	resp.Close()

	cookies := client.Cookies(srv.URL)
	if len(cookies) != 1 || cookies[0].Name != "STOKEN" || cookies[0].Value != "fresh" {
		t.Fatalf("unexpected session cookies: %#v", cookies)
	}
}

func TestSmallFileFastPathSkipsRangeProbeAndSidecars(t *testing.T) {
	body := payload(64 * 1024)
	var getCalls atomic.Int64
	var sawRange atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		getCalls.Add(1)
		if r.Header.Get("Range") != "" {
			sawRange.Store(true)
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "sub", "small.bin")
	prog := NewLiveProgress(0, 0)
	out := DownloadHTTP(HTTPJob{
		URL:              srv.URL + "/small.bin",
		Dest:             dest,
		Part:             dest + ".part",
		MetaPath:         dest + ".qg.json",
		Connections:      16,
		Progress:         prog,
		Ctrl:             NewControl(),
		Limiter:          NewDownloadLimiter(0),
		ExpectedSize:     uint64(len(body)),
		SkipDiskCheck:    true,
		FastFinalize:     true,
		PreserveDestName: true,
	})
	if out.Kind != OutcomeCompleted || out.Size != uint64(len(body)) {
		t.Fatalf("outcome = %+v", out)
	}
	if getCalls.Load() != 1 || sawRange.Load() {
		t.Fatalf("expected 1 plain GET without Range probe, got calls=%d sawRange=%v", getCalls.Load(), sawRange.Load())
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("downloaded file mismatch: err=%v len=%d", err, len(got))
	}
	if exists(dest+".part") || exists(dest+".qg.json") {
		t.Fatal("sidecars should not remain after fast-path download")
	}
}

func TestMultiRangeReusesFinalURLWithoutLeakingCookiesAndSkipsFinalMetaSave(t *testing.T) {
	body := payload(5 * 1024 * 1024)
	var originRangeHits atomic.Int64
	var cdnHits atomic.Int64
	var cdnSawCookie atomic.Bool
	var originSawCookie atomic.Bool
	var fallbackTriggered atomic.Bool

	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit := cdnHits.Add(1)
		if r.Header.Get("Cookie") != "" {
			cdnSawCookie.Store(true)
		}
		// 第 3 次访问模拟 CDN 节点临时失效（403），验证会自动回退到原 URL 续传。
		if hit == 3 && !fallbackTriggered.Swap(true) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "big.bin", time.Unix(0, 0), bytes.NewReader(body))
	}))
	defer cdnSrv.Close()
	cdnLocalhostURL := strings.Replace(cdnSrv.URL, "127.0.0.1", "localhost", 1)

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			originSawCookie.Store(true)
		}
		if r.Header.Get("Range") == "bytes=0-1" {
			http.Redirect(w, r, cdnLocalhostURL+"/cdn/big.bin", http.StatusFound)
			return
		}
		originRangeHits.Add(1)
		http.ServeContent(w, r, "big.bin", time.Unix(0, 0), bytes.NewReader(body))
	}))
	defer originSrv.Close()

	dest := filepath.Join(t.TempDir(), "big.bin")
	out := DownloadHTTP(HTTPJob{
		URL:         originSrv.URL + "/orig/big.bin",
		Dest:        dest,
		Part:        dest + ".part",
		MetaPath:    dest + ".qg.json",
		Connections: 4,
		Cookies:     "BDUSS=topsecret",
		Progress:    NewLiveProgress(0, 0),
		Ctrl:        NewControl(),
		MaxPartSize: 1024 * 1024,
		Limiter:     NewDownloadLimiter(0),
	})
	if out.Kind != OutcomeCompleted {
		t.Fatalf("outcome = %+v", out)
	}
	if cdnSawCookie.Load() {
		t.Fatal("cookie leaked to cross-host FinalURL CDN")
	}
	if !originSawCookie.Load() {
		t.Fatal("origin URL should receive Cookie")
	}
	if cdnHits.Load() < 2 || !fallbackTriggered.Load() || originRangeHits.Load() == 0 {
		t.Fatalf("expected FinalURL reuse + fallback: cdnHits=%d fallback=%v originRangeHits=%d",
			cdnHits.Load(), fallbackTriggered.Load(), originRangeHits.Load())
	}
	got, _ := os.ReadFile(dest)
	if !bytes.Equal(got, body) {
		t.Fatal("reused/fallback content mismatch")
	}
	if exists(dest+".part") || exists(dest+".qg.json") {
		t.Fatal("sidecars left behind")
	}
}

// 转存链路每次换链都会生成新的转存副本（fs_id 变 → fid 变），但 /file/<content-key>
// 不变；续传身份必须以内容键为主，否则暂停/恢复会从 0 重下。
func TestBaiduResumeFileKeyPrefersContentKey(t *testing.T) {
	old := "https://bd-ct23.baidupcs.com/file/f861c6687ub13aec02b74700191a711f?fid=3996502875-250528-111110&vuk=9"
	newer := "https://bdd0.baidupcs.com/file/f861c6687ub13aec02b74700191a711f?fid=3996502875-250528-222220&vuk=9"
	if !sameResumeURL(old, newer) {
		t.Fatal("同一内容键（不同 CDN host、不同转存副本 fid）必须视为同一文件")
	}
	if key := baiduResumeFileKey(old); !strings.HasPrefix(key, "path:") {
		t.Fatalf("应优先用内容键，实际 %q", key)
	}
	// 内容键不同且 fid 也不同（不同文件）才不匹配；同 fid 不同 path 是同一文件的 CDN 变体。
	if sameResumeURL(old, "https://bd-ct23.baidupcs.com/file/OTHERKEY?fid=3996502875-250528-999990&vuk=9") {
		t.Fatal("不同内容键且不同 fid 不能匹配")
	}
	if sameResumeURL(old, "https://bdd0.baidupcs.com/file/f861c6687ub13aec02b74700191a711f?fid=3996502875-250528-222220&vuk=8") {
		t.Fatal("跨账号（vuk 不同）不能匹配")
	}
	// 没有 /file/ 段时退回 fid；host 不同才会走到 key 比较。
	a := "https://c.pcs.baidu.com/rest/2.0/pcs/file?fid=1-250528-9&vuk=9"
	b := "https://d.pcs.baidu.com/rest/2.0/pcs/file?fid=1-250528-9&vuk=9"
	if !sameResumeURL(a, b) {
		t.Fatal("无内容键时应按 fid 兜底匹配")
	}
	if key := baiduResumeFileKey(a); !strings.HasPrefix(key, "fid:") {
		t.Fatalf("无内容键时应退回 fid，实际 %q", key)
	}
}

// 恢复时要把 .part 里已验证的字节作为初始进度上报，否则界面会闪回 0%。
func TestResumeBaselineReportsVerifiedBytes(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "a.zip")
	part, metaPath := dest+".part", dest+".qg.json"
	data := make([]byte, 200)
	data[0], data[1], data[2], data[3] = 'P', 'K', 3, 4 // zip 头，避免 trustedDone 误判空洞
	data[100], data[125], data[150] = 1, 1, 7
	os.WriteFile(part, data, 0o644)
	oldURL := "https://bd-ct23.baidupcs.com/file/key1?fid=1-250528-1&vuk=9"
	b, _ := json.Marshal(ResumeMeta{URL: oldURL, Size: 200, Parts: []PartMeta{{0, 99, 100}, {100, 199, 50}}})
	os.WriteFile(metaPath, b, 0o644)
	newURL := "https://bdd0.baidupcs.com/file/key1?fid=1-250528-2&vuk=9" // 换链：同内容键、不同 fid

	if got := ResumeBaseline(part, metaPath, newURL, 200, "a.zip"); got != 150 {
		t.Fatalf("baseline = %d, want 150", got)
	}
	if got := ResumeBaseline(part, metaPath, newURL, 999, "a.zip"); got != 0 {
		t.Fatalf("size mismatch baseline = %d, want 0", got)
	}
	if got := ResumeBaseline(part, metaPath, "https://bdd0.baidupcs.com/file/key2?fid=1-250528-2&vuk=9", 200, "a.zip"); got != 0 {
		t.Fatalf("different content key baseline = %d, want 0", got)
	}
}
