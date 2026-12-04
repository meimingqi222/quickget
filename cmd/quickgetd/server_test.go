package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
	_ "github.com/meimingqi222/quickget/internal/providers/all"
	"github.com/meimingqi222/quickget/internal/providers/baidu"
)

const testToken = "01234567890123456789012345678901"

func newTestDaemon(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	root, err := canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newServer(testToken, root).routes())
	t.Cleanup(srv.Close)
	return srv, root
}

func call(t *testing.T, srv *httptest.Server, method, path, auth, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestWriteCaptchaChallengeIncludesKindAndStage(t *testing.T) {
	rec := httptest.NewRecorder()
	ce := &core.CaptchaError{VcodeStr: "challenge", Kind: core.CaptchaKindShareDownload, Err: errors.New("需要验证码")}
	if !writeCaptchaChallenge(rec, ce, "https://pan.baidu.com/s/1abc", "BDUSS=x", core.CaptchaStageResolve) {
		t.Fatal("captcha challenge not written")
	}
	if rec.Code != http.StatusPreconditionRequired {
		t.Fatalf("status = %d", rec.Code)
	}
	var resp captchaResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.NeedCaptcha || resp.CaptchaKind != core.CaptchaKindShareDownload || resp.CaptchaStage != core.CaptchaStageResolve || resp.VcodeStr != "challenge" {
		t.Fatalf("unexpected captcha response: %+v", resp)
	}
}

func TestBearerAuthRequiresExactSchemeAndToken(t *testing.T) {
	srv, _ := newTestDaemon(t)
	if code, _ := call(t, srv, "GET", "/v1/health", "Bearer "+testToken, ""); code != 200 {
		t.Fatalf("valid token rejected: %d", code)
	}
	for _, auth := range []string{"", "bearer " + testToken, "Bearer " + testToken + "x", "Bearer short"} {
		if code, body := call(t, srv, "GET", "/v1/health", auth, ""); code != 401 || body != "" {
			t.Errorf("%q -> %d %q", auth, code, body)
		}
	}
	if code, body := call(t, srv, "GET", "/healthz", "", ""); code != 200 || !strings.Contains(body, `"service":"quickgetd"`) {
		t.Fatalf("healthz: %d %s", code, body)
	}
}

func TestDestinationStaysBeneathCanonicalRoot(t *testing.T) {
	root, _ := canonicalize(t.TempDir())
	if got, err := resolveDestination(root, "nested"); err != nil || got != filepath.Join(root, "nested") {
		t.Fatalf("got %s %v", got, err)
	}
	if _, err := resolveDestination(root, "../escape"); err == nil {
		t.Fatal("parent escape accepted")
	}
	if _, err := resolveDestination(root, filepath.Join(os.TempDir(), "outside-quickgetd")); err == nil {
		t.Fatal("outside absolute path accepted")
	}
	if _, err := resolveDestination(root, "/abs-root-only"); err == nil {
		t.Fatal("rooted path outside download dir accepted")
	}
	for name, want := range map[string]bool{"file.bin": true, "../file.bin": false, "sub/file.bin": false, "": false, ".": false, "..": false} {
		if validFilename(name) != want {
			t.Errorf("validFilename(%q) != %v", name, want)
		}
	}
}

func TestListenMustBeLoopbackIP(t *testing.T) {
	for addr, ok := range map[string]bool{"127.0.0.1:18667": true, "[::1]:1": true, "0.0.0.0:18667": false, "localhost:18667": false, "192.168.1.2:1": false, "nope": false} {
		if (checkLoopback(addr) == nil) != ok {
			t.Errorf("%s accepted=%v", addr, !ok)
		}
	}
}

func TestCreateDownloadValidatesInput(t *testing.T) {
	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken
	cases := []struct {
		body string
		code int
		msg  string
	}{
		{`not json`, 400, "请求 JSON 无效"},
		{`{"destination":"x"}`, 400, "请求 JSON 无效"},
		{`{"url":"ftp://h/a","destination":"x"}`, 400, "仅支持 HTTP(S)，connections 必须大于 0"},
		{`{"url":"https://h/a","destination":"x","connections":0}`, 400, "仅支持 HTTP(S)，connections 必须大于 0"},
		{`{"url":"https://h/a","destination":"../x"}`, 400, "destination 不得包含 .."},
		{`{"url":"https://h/a","destination":"x","filename":"a/b"}`, 400, "filename 必须是单个文件名"},
		{`{"url":"https://h/a","destination":"` + strings.Repeat("a", 17*1024) + `"}`, 400, "请求体无效或过大"},
	}
	for _, c := range cases {
		if code, body := call(t, srv, "POST", "/v1/downloads", auth, c.body); code != c.code || body != c.msg {
			t.Errorf("%.40s -> %d %q", c.body, code, body)
		}
	}
	if code, _ := call(t, srv, "GET", "/v1/downloads/nope", auth, ""); code != 404 {
		t.Errorf("unknown id -> %d", code)
	}
}

type view struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	DownloadedBytes uint64 `json:"downloaded_bytes"`
	TotalBytes      uint64 `json:"total_bytes"`
	Result          *struct {
		Path  *string `json:"path"`
		Error *string `json:"error"`
	} `json:"result"`
}

func waitDone(t *testing.T, srv *httptest.Server, id string) view {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		_, body := call(t, srv, "GET", "/v1/downloads/"+id, "Bearer "+testToken, "")
		var v view
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("bad view %s", body)
		}
		if v.Status != "downloading" && v.Status != "probing" && v.Status != "queued" {
			return v
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("download did not finish")
	return view{}
}

func TestDownloadLifecycleMatchesContract(t *testing.T) {
	data := bytes.Repeat([]byte("quickget"), 200_000)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer origin.Close()
	srv, root := newTestDaemon(t)
	auth := "Bearer " + testToken

	code, body := call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+origin.URL+`/f.bin","destination":"task1","connections":4}`)
	if code != 202 {
		t.Fatalf("create: %d %s", code, body)
	}
	var created struct{ ID string }
	json.Unmarshal([]byte(body), &created)
	v := waitDone(t, srv, created.ID)
	if v.Status != "completed" || v.Result == nil || v.Result.Path == nil || v.Result.Error != nil || v.TotalBytes != uint64(len(data)) {
		t.Fatalf("view %+v", v)
	}
	if *v.Result.Path != filepath.Join(root, "task1", "f.bin") {
		t.Fatalf("path %s", *v.Result.Path)
	}
	if got, _ := os.ReadFile(*v.Result.Path); !bytes.Equal(got, data) {
		t.Fatal("content mismatch")
	}

	missing := httptest.NewServer(http.NotFoundHandler())
	defer missing.Close()
	code, body = call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+missing.URL+`/missing","destination":"task2"}`)
	json.Unmarshal([]byte(body), &created)
	if v := waitDone(t, srv, created.ID); v.Status != "failed" || v.Result == nil || v.Result.Error == nil || v.Result.Path != nil {
		t.Fatalf("failed view %+v (%d %s)", v, code, body)
	}
}

func TestCancelMarksDownloadCancelled(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000000")
		w.Write([]byte("x"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer origin.Close()
	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken
	_, body := call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+origin.URL+`/slow","destination":"c","connections":1}`)
	var created struct{ ID string }
	json.Unmarshal([]byte(body), &created)
	time.Sleep(300 * time.Millisecond)
	if code, _ := call(t, srv, "POST", "/v1/downloads/"+created.ID+"/cancel", auth, ""); code != 200 {
		t.Fatalf("cancel -> %d", code)
	}
	if v := waitDone(t, srv, created.ID); v.Status != "cancelled" || v.Result != nil {
		t.Fatalf("view %+v", v)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken
	if _, body := call(t, srv, "PUT", "/v1/settings", auth, `{"download_speed_limit_bps":1024}`); !strings.Contains(body, `"download_speed_limit_bps":1024`) {
		t.Fatalf("put: %s", body)
	}
	if _, body := call(t, srv, "GET", "/v1/settings", auth, ""); !strings.Contains(body, `"download_speed_limit_bps":1024`) {
		t.Fatalf("get: %s", body)
	}
	if _, body := call(t, srv, "PUT", "/v1/settings", auth, `{}`); !strings.Contains(body, `"download_speed_limit_bps":0`) {
		t.Fatalf("reset: %s", body)
	}
}

func TestResolveBaiduValidatesInputBeforeNetwork(t *testing.T) {
	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken
	if code, body := call(t, srv, "POST", "/v1/baidu/resolve", auth, `{"share_url":" ","cookies":"BDUSS=x"}`); code != 400 || body != "分享链接和登录 Cookie 均不能为空" {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := call(t, srv, "POST", "/v1/baidu/resolve", auth, `{"cookies":"x"}`); code != 400 || body != "请求 JSON 无效" {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := call(t, srv, "POST", "/v1/baidu/resolve", auth, `{"share_url":"https://example.com/a","cookies":"x"}`); code != 502 || !strings.Contains(body, "不是百度网盘分享链接") {
		t.Fatalf("%d %s", code, body)
	}
	if code, body := call(t, srv, "POST", "/v1/baidu/list", auth, `{"share_url":" ","cookies":"BDUSS=x"}`); code != 400 {
		t.Fatalf("list blank: %d %s", code, body)
	}
	if code, body := call(t, srv, "POST", "/v1/baidu/list", auth, `{"share_url":"https://example.com/a","cookies":"x"}`); code != 502 {
		t.Fatalf("list non-baidu: %d %s", code, body)
	}
}

func TestDownloadRelPathAndValidation(t *testing.T) {
	data := []byte("nested-folder-content")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "doc.txt", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer origin.Close()
	srv, root := newTestDaemon(t)
	auth := "Bearer " + testToken

	// 拒绝父目录穿越与绝对路径。
	for _, bad := range []string{"../escape.txt", "a/../b.txt", "/abs/path.txt"} {
		if code, _ := call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+origin.URL+`/f","destination":"task1","rel_path":"`+bad+`"}`); code != 400 {
			t.Errorf("rel_path %q -> %d, want 400", bad, code)
		}
	}

	code, body := call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+origin.URL+`/f","destination":"task1","rel_path":"sub/dir/doc.txt","connections":1}`)
	if code != 202 {
		t.Fatalf("create nested: %d %s", code, body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal([]byte(body), &created)
	v := waitDone(t, srv, created.ID)
	wantPath := filepath.Join(root, "task1", "sub", "dir", "doc.txt")
	if v.Status != "completed" || v.Result == nil || v.Result.Path == nil || *v.Result.Path != wantPath {
		t.Fatalf("nested view %+v, want path %s", v, wantPath)
	}
	if got, _ := os.ReadFile(wantPath); !bytes.Equal(got, data) {
		t.Fatal("nested content mismatch")
	}
}

func TestBaiduScanValidatesInputAndNotFound(t *testing.T) {
	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken
	if code, body := call(t, srv, "POST", "/v1/baidu/scan", auth, `{"share_url":" ","cookies":"BDUSS=x"}`); code != 400 || body != "分享链接和登录 Cookie 均不能为空" {
		t.Fatalf("blank: %d %s", code, body)
	}
	if code, body := call(t, srv, "POST", "/v1/baidu/scan", auth, `{"cookies":"x"}`); code != 400 {
		t.Fatalf("missing url: %d %s", code, body)
	}
	if code, body := call(t, srv, "POST", "/v1/baidu/scan", auth, `{"share_url":"https://example.com/a","cookies":"x"}`); code != 502 || !strings.Contains(body, "不是百度网盘分享链接") {
		t.Fatalf("non-baidu: %d %s", code, body)
	}
	if code, _ := call(t, srv, "GET", "/v1/baidu/scan/missing", auth, ""); code != 404 {
		t.Fatalf("get missing: %d", code)
	}
	if code, _ := call(t, srv, "POST", "/v1/baidu/scan/missing/cancel", auth, ""); code != 404 {
		t.Fatalf("cancel missing: %d", code)
	}
}

type stubBaiduProvider struct {
	baidu.Baidu
	probeFn  func(ctx context.Context, req core.NetdiskRequest, cookies, ua string) (*core.ShareEnumResult, error)
	streamFn func(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error
}

func (p stubBaiduProvider) ProbeRoot(ctx context.Context, req core.NetdiskRequest, cookies, ua string) (*core.ShareEnumResult, error) {
	return p.probeFn(ctx, req, cookies, ua)
}

func (p stubBaiduProvider) StreamEnumerate(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error {
	return p.streamFn(ctx, sess, req, ua, onBatch, onProgress)
}

func TestBaiduScanStreamingIncrementalAndResolveCacheHit(t *testing.T) {
	root, err := canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(testToken, root)

	batch1Done := make(chan struct{})
	allowBatch2 := make(chan struct{})
	expires := time.Now().Add(2 * time.Hour).Unix()

	core.RegisterProvider(stubBaiduProvider{
		probeFn: func(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string) (*core.ShareEnumResult, error) {
			return &core.ShareEnumResult{
				Provider: "baidu",
				ShareURL: req.ShareURL,
				RootName: "资料包",
				ShareID:  "10001",
				UK:       "20002",
				Extra:    map[string]string{"bdclnd": "fresh-randsk"},
			}, nil
		},
		streamFn: func(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error {
			onBatch([]core.ShareEnumItem{
				{FsID: "101", Name: "a.pdf", RelPath: "a.pdf", Size: 100, Dlink: "https://d.pcs.baidu.com/file/a", ExpiresAt: expires},
				{FsID: "102", Name: "b.pdf", RelPath: "sub/b.pdf", Size: 200, Dlink: "https://d.pcs.baidu.com/file/b", ExpiresAt: expires},
			})
			close(batch1Done)
			select {
			case <-allowBatch2:
			case <-ctx.Done():
				return ctx.Err()
			}
			onBatch([]core.ShareEnumItem{
				{FsID: "103", Name: "c.pdf", RelPath: "sub/c.pdf", Size: 300, Dlink: "https://d.pcs.baidu.com/file/c", ExpiresAt: expires},
			})
			return nil
		},
	})
	defer core.RegisterProvider(baidu.Baidu{})

	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	auth := "Bearer " + testToken

	code, body := call(t, srv, "POST", "/v1/baidu/scan", auth, `{"share_url":"https://pan.baidu.com/s/1abc","cookies":"BDUSS=secret"}`)
	if code != 202 {
		t.Fatalf("start scan: %d %s", code, body)
	}
	if strings.Contains(body, "secret") || strings.Contains(body, "d.pcs.baidu.com") {
		t.Fatalf("scan response leaked secret/dlink: %s", body)
	}
	var startResp scanBaiduResponse
	if err := json.Unmarshal([]byte(body), &startResp); err != nil {
		t.Fatalf("unmarshal start: %v", err)
	}
	if startResp.SessionID == "" || startResp.Status != "scanning" || startResp.RootName != "资料包" || startResp.BDCLND != "fresh-randsk" {
		t.Fatalf("unexpected startResp: %+v", startResp)
	}

	// 等第一批吐出，立刻拉取增量并验证缓存直链命中（无需访问外网）。
	<-batch1Done
	if code, _ := call(t, srv, "GET", "/v1/baidu/scan/"+startResp.SessionID+"?offset=-1", auth, ""); code != 400 {
		t.Fatalf("negative offset -> %d, want 400", code)
	}
	code, body = call(t, srv, "GET", "/v1/baidu/scan/"+startResp.SessionID+"?offset=0", auth, "")
	if code != 200 {
		t.Fatalf("poll batch1: %d %s", code, body)
	}
	if strings.Contains(body, "d.pcs.baidu.com") {
		t.Fatalf("poll response leaked dlink: %s", body)
	}
	var poll1 scanBaiduResponse
	_ = json.Unmarshal([]byte(body), &poll1)
	if poll1.Status != "scanning" || poll1.NextOffset != 2 || poll1.TotalFiles != 2 || len(poll1.Files) != 2 || poll1.BDCLND != "fresh-randsk" {
		t.Fatalf("unexpected poll1: %+v", poll1)
	}

	// 扫描尚在进行时并发调用 /v1/baidu/resolve，应直接命中缓存的 dlink。
	code, body = call(t, srv, "POST", "/v1/baidu/resolve", auth, `{"share_url":"https://pan.baidu.com/s/1abc","cookies":"BDUSS=secret","session_id":"`+startResp.SessionID+`","items":[{"fs_id":"101","filename":"a.pdf","rel_path":"a.pdf","size":100}]}`)
	if code != 200 {
		t.Fatalf("resolve cached: %d %s", code, body)
	}
	var resolved []resolvedFile
	if err := json.Unmarshal([]byte(body), &resolved); err != nil || len(resolved) != 1 || resolved[0].Dlink != "https://d.pcs.baidu.com/file/a" {
		t.Fatalf("resolved: %+v (%v)", resolved, err)
	}

	// 放行第二批并等待扫描完成。
	close(allowBatch2)
	deadline := time.Now().Add(5 * time.Second)
	var poll2 scanBaiduResponse
	for time.Now().Before(deadline) {
		code, body = call(t, srv, "GET", "/v1/baidu/scan/"+startResp.SessionID+"?offset=2", auth, "")
		if code != 200 {
			t.Fatalf("poll batch2: %d %s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &poll2)
		if poll2.Status == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if poll2.Status != "completed" || poll2.TotalFiles != 3 || poll2.TotalSize != 600 || poll2.NextOffset != 3 || len(poll2.Files) != 1 || poll2.Files[0].FsID != "103" {
		t.Fatalf("unexpected poll2: %+v", poll2)
	}
}

func TestBaiduScanCancelStopsBackgroundEnumerate(t *testing.T) {
	root, err := canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(testToken, root)
	ctxCancelled := make(chan struct{})

	core.RegisterProvider(stubBaiduProvider{
		probeFn: func(ctx context.Context, req core.NetdiskRequest, rawCookies, ua string) (*core.ShareEnumResult, error) {
			return &core.ShareEnumResult{
				Provider: "baidu",
				ShareURL: req.ShareURL,
				RootName: "大目录",
				ShareID:  "1",
				UK:       "2",
			}, nil
		},
		streamFn: func(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error {
			<-ctx.Done()
			close(ctxCancelled)
			return ctx.Err()
		},
	})
	defer core.RegisterProvider(baidu.Baidu{})

	srv := httptest.NewServer(s.routes())
	defer srv.Close()
	auth := "Bearer " + testToken

	code, body := call(t, srv, "POST", "/v1/baidu/scan", auth, `{"share_url":"https://pan.baidu.com/s/1abc","cookies":"BDUSS=x"}`)
	if code != 202 {
		t.Fatalf("start: %d %s", code, body)
	}
	var startResp scanBaiduResponse
	_ = json.Unmarshal([]byte(body), &startResp)

	code, body = call(t, srv, "POST", "/v1/baidu/scan/"+startResp.SessionID+"/cancel", auth, "")
	if code != 200 || !strings.Contains(body, `"status":"cancelled"`) {
		t.Fatalf("cancel: %d %s", code, body)
	}
	select {
	case <-ctxCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("background streamEnumerate ctx was not cancelled")
	}
}

type mockStreamPlugin struct{}

func (mockStreamPlugin) ID() string          { return "mock-pan" }
func (mockStreamPlugin) DisplayName() string { return "模拟网盘" }
func (mockStreamPlugin) Matches(u string) bool {
	return strings.HasPrefix(u, "https://pan.mock.example/s/")
}
func (mockStreamPlugin) DownloadUA() string  { return "MockUA/1.0" }
func (mockStreamPlugin) MaxPartSize() uint64 { return 0 }
func (mockStreamPlugin) CheckLogin(string, string) (core.AccountInfo, error) {
	return core.AccountInfo{LoggedIn: true, Speed: core.SpeedFull}, nil
}
func (mockStreamPlugin) Resolve(req core.NetdiskRequest, _, _ string) ([]core.ResolvedFile, error) {
	return []core.ResolvedFile{{FsID: "m1", Filename: "m1.txt", RelPath: "m1.txt", Size: 10, Dlink: "https://dl.mock.example/m1"}}, nil
}
func (mockStreamPlugin) Enumerate(_ context.Context, req core.NetdiskRequest, _, _ string, _ func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	return &core.ShareEnumResult{
		Provider: "mock-pan",
		ShareURL: req.ShareURL,
		RootName: "MockDir",
		Files:    []core.ShareEnumItem{{FsID: "m1", Name: "m1.txt", RelPath: "m1.txt", Size: 10, Dlink: "https://dl.mock.example/m1"}},
	}, nil
}
func (mockStreamPlugin) ProbeRoot(_ context.Context, req core.NetdiskRequest, _, _ string) (*core.ShareEnumResult, error) {
	return &core.ShareEnumResult{
		Provider: "mock-pan",
		ShareURL: req.ShareURL,
		RootName: "MockDir",
		Extra:    map[string]string{"stoken": "mock-token"},
	}, nil
}
func (mockStreamPlugin) StreamEnumerate(_ context.Context, _ *core.ShareEnumResult, _ core.NetdiskRequest, _ string, onBatch func([]core.ShareEnumItem), _ func(core.EnumProgress)) error {
	onBatch([]core.ShareEnumItem{
		{FsID: "m1", Name: "m1.txt", RelPath: "dir/m1.txt", Size: 10, Dlink: "https://dl.mock.example/m1"},
		{FsID: "m2", Name: "m2.txt", RelPath: "dir/m2.txt", Size: 20, Dlink: "https://dl.mock.example/m2"},
	})
	return nil
}
func (mockStreamPlugin) PrepareSession(_ context.Context, req core.NetdiskRequest, _, _ string, meta map[string]string) (*core.ShareEnumResult, error) {
	return &core.ShareEnumResult{Provider: "mock-pan", ShareURL: req.ShareURL, Extra: meta}, nil
}
func (mockStreamPlugin) ResolveBatch(_ context.Context, _ *core.ShareEnumResult, items []core.ShareEnumItem, _ string) ([]core.ResolvedFile, error) {
	out := make([]core.ResolvedFile, 0, len(items))
	for _, it := range items {
		dlink := it.Dlink
		if dlink == "" {
			dlink = "https://dl.mock.example/fresh/" + it.FsID
		}
		out = append(out, core.ResolvedFile{FsID: it.FsID, Filename: it.Name, RelPath: it.RelPath, Size: it.Size, Dlink: dlink})
	}
	return out, nil
}

func TestGenericNetdiskPluginEndpoints(t *testing.T) {
	core.RegisterProvider(mockStreamPlugin{})
	defer core.UnregisterProvider("mock-pan")

	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken

	// 1. /v1/netdisk/providers 返回所有已注册插件及能力（含内置 baidu、quark 与动态注册的 mock-pan）。
	code, body := call(t, srv, "GET", "/v1/netdisk/providers", auth, "")
	if code != 200 || !strings.Contains(body, `"id":"baidu"`) || !strings.Contains(body, `"id":"quark"`) || !strings.Contains(body, `"id":"mock-pan"`) {
		t.Fatalf("providers: %d %s", code, body)
	}

	// 2. /v1/netdisk/scan 自动按 URL 识别到 mock-pan 插件并流式扫描。
	code, body = call(t, srv, "POST", "/v1/netdisk/scan", auth, `{"share_url":"https://pan.mock.example/s/abc","cookies":"SID=1"}`)
	if code != 202 {
		t.Fatalf("generic scan start: %d %s", code, body)
	}
	var startResp scanBaiduResponse
	_ = json.Unmarshal([]byte(body), &startResp)
	if startResp.Provider != "mock-pan" || startResp.SessionID == "" {
		t.Fatalf("unexpected startResp: %+v", startResp)
	}

	deadline := time.Now().Add(5 * time.Second)
	var pollResp scanBaiduResponse
	for time.Now().Before(deadline) {
		code, body = call(t, srv, "GET", "/v1/netdisk/scan/"+startResp.SessionID+"?offset=0", auth, "")
		if code != 200 {
			t.Fatalf("generic scan poll: %d %s", code, body)
		}
		_ = json.Unmarshal([]byte(body), &pollResp)
		if pollResp.Status == "completed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pollResp.Status != "completed" || pollResp.TotalFiles != 2 || pollResp.Provider != "mock-pan" {
		t.Fatalf("unexpected pollResp: %+v", pollResp)
	}

	// 3. /v1/netdisk/resolve 自动命中会话缓存直链。
	code, body = call(t, srv, "POST", "/v1/netdisk/resolve", auth, `{"share_url":"https://pan.mock.example/s/abc","cookies":"SID=1","session_id":"`+startResp.SessionID+`","items":[{"fs_id":"m2","filename":"m2.txt","rel_path":"dir/m2.txt","size":20}]}`)
	if code != 200 || !strings.Contains(body, `"dlink":"https://dl.mock.example/m2"`) {
		t.Fatalf("generic resolve: %d %s", code, body)
	}
}

func TestBatchDownloadsAndWaitEndpoints(t *testing.T) {
	releaseFast := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/slow") {
			w.Header().Set("Content-Length", "100000000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("x"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		<-releaseFast
		data := []byte("fast-small-payload")
		w.Header().Set("Content-Length", "18")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}))
	defer origin.Close()

	srv, _ := newTestDaemon(t)
	auth := "Bearer " + testToken

	code, body := call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+origin.URL+`/slow","destination":"t1","connections":1}`)
	if code != 202 {
		t.Fatalf("create slow: %d %s", code, body)
	}
	var slowID struct{ ID string }
	_ = json.Unmarshal([]byte(body), &slowID)

	code, body = call(t, srv, "POST", "/v1/downloads", auth, `{"url":"`+origin.URL+`/fast","destination":"t1","expected_size":18,"connections":4}`)
	if code != 202 {
		t.Fatalf("create fast: %d %s", code, body)
	}
	var fastID struct{ ID string }
	_ = json.Unmarshal([]byte(body), &fastID)

	// 1. 批量查询两个正在进行的下载。
	code, body = call(t, srv, "POST", "/v1/downloads/batch", auth, `{"ids":["`+slowID.ID+`","`+fastID.ID+`"]}`)
	if code != 200 {
		t.Fatalf("batch query: %d %s", code, body)
	}
	var batchResp struct {
		Downloads map[string]view `json:"downloads"`
	}
	if err := json.Unmarshal([]byte(body), &batchResp); err != nil || len(batchResp.Downloads) != 2 {
		t.Fatalf("unexpected batch resp: %v %s", err, body)
	}

	// 2. 启动长轮询 wait（timeout 3s），50ms 后放行 fast 下载，验证在远小于 3s 内立刻唤醒返回。
	go func() {
		time.Sleep(60 * time.Millisecond)
		close(releaseFast)
	}()
	start := time.Now()
	code, body = call(t, srv, "GET", "/v1/downloads/wait?ids="+slowID.ID+","+fastID.ID+"&timeout_ms=3000", auth, "")
	elapsed := time.Since(start)
	if code != 200 || elapsed > 1500*time.Millisecond {
		t.Fatalf("wait failed or too slow: code=%d elapsed=%v body=%s", code, elapsed, body)
	}
	var waitResp struct {
		Downloads map[string]view `json:"downloads"`
	}
	_ = json.Unmarshal([]byte(body), &waitResp)
	if waitResp.Downloads[fastID.ID].Status != "completed" {
		t.Fatalf("expected fast download completed on wakeup, got %+v", waitResp.Downloads[fastID.ID])
	}

	_, _ = call(t, srv, "POST", "/v1/downloads/"+slowID.ID+"/cancel", auth, "")
}
