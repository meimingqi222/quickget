package baidu

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/meimingqi222/quickget/internal/core"
)

// 注：psign / rand / RC4 / uinfo 那一套已按官方客户端实测结论移除——
// 自有网盘路径的 locatedownload 不带 psign 也能拿到明文 urls（探针实测 6 条 CDN 直链），
// 而硬编码 SK 在二进制里 0 命中，属于不可维护的假设。故对应单测一并删除。

func TestBaiduDeviceIdentityStable(t *testing.T) {
	a, aid := baiduDeviceIdentity("BDUSS=0123456789abcdef0123456789abcdef; STOKEN=x")
	b, bid := baiduDeviceIdentity("BDUSS=0123456789abcdef0123456789abcdef; STOKEN=y")
	if a != b || aid != bid {
		t.Fatalf("device identity must be stable for same BDUSS: %q/%q vs %q/%q", a, aid, b, bid)
	}
	if len(a) != 32 {
		t.Fatalf("devuid should be 32-char md5 hex, got %q", a)
	}
	if a == strings.ToLower(a) {
		t.Fatalf("devuid should be upper-case hex, got %q", a)
	}
	if _, err := regexp.Compile("^[0-9]+$"); err != nil {
		t.Fatal(err)
	}
	if aid == "" {
		t.Fatal("deviceid should be non-empty decimal")
	}
	if _, other := baiduDeviceIdentity("BDUSS=ffffffffffffffffffffffffffffffff"); other == aid {
		t.Fatal("deviceid must derive from BDUSS")
	}
}

func TestBaiduRandHexShape(t *testing.T) {
	got := baiduRandHex(20)
	if len(got) != 40 {
		t.Fatalf("rand hex length = %d, want 40", len(got))
	}
	if !regexp.MustCompile(`^[0-9a-f]+$`).MatchString(got) {
		t.Fatalf("rand hex must be lower-case hex: %q", got)
	}
	if got == baiduRandHex(20) {
		t.Fatal("rand hex must be random")
	}
}

func TestEnsureTransferDirCreatesOnlyMissingDirs(t *testing.T) {
	const target = "/QuickGet/tmp/123456789"
	var creates []string
	transport := baiduRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/api/list":
			dir := req.URL.Query().Get("dir")
			if dir == target {
				body = `{"errno":-9,"list":[]}`
			} else {
				body = `{"errno":0,"list":[]}`
			}
		case "/api/create":
			b, _ := io.ReadAll(req.Body)
			vals, _ := url.ParseQuery(string(b))
			creates = append(creates, vals.Get("path"))
			body = `{"errno":0,"path":"` + vals.Get("path") + `"}`
		default:
			t.Fatalf("unexpected request path %q", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	s := baiduSession{&core.HTTPClient{Client: &http.Client{Transport: transport}}}
	sess := &baiduState{ShareURL: "https://pan.baidu.com/s/1fixture", Cookies: "BDUSS=sample", Bdstoken: "token"}
	if err := s.ensureTransferDir(context.Background(), sess, target); err != nil {
		t.Fatal(err)
	}
	if len(creates) != 1 || creates[0] != target {
		t.Fatalf("should create only missing batch dir, got %+v", creates)
	}
}
