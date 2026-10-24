package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
}
