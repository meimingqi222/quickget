package cli

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/meimingqi222/quickget/internal/core"
	_ "github.com/meimingqi222/quickget/internal/providers/all"
)

func TestParseArgsSupportsInlineShortAndRejectsUnknown(t *testing.T) {
	opts, err := ParseArgs([]string{
		"-d", "/tmp/out",
		"--connections=8",
		"-o", "custom.bin",
		"--limit=512",
		"--pwd=abcd",
		"--remote-dir=/docs",
		"-q",
		"https://example.com/file.bin",
	})
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	if opts.Dir != "/tmp/out" || opts.Connections != 8 || opts.Output != "custom.bin" || opts.LimitKiB != 512 || opts.Pwd != "abcd" || opts.RemoteDir != "/docs" || !opts.Quiet || len(opts.URLs) != 1 {
		t.Fatalf("unexpected opts: %+v", opts)
	}
	if _, err := ParseArgs([]string{"--unknown-flag", "https://example.com/a"}); err == nil {
		t.Fatal("expected unknown flag error")
	}
	if _, err := ParseArgs([]string{"--connections", "0", "https://example.com/a"}); err == nil {
		t.Fatal("expected invalid connections error")
	}
	if _, err := ParseArgs([]string{"--dir"}); err == nil {
		t.Fatal("expected missing value error")
	}
}

func TestRunProvidersListsBuiltins(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run([]string{"--providers"}, &stdout, &stderr, RunConfig{ProgramName: "quickget-cli", NoSignals: true})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "baidu") || !strings.Contains(out, "quark") || !strings.Contains(out, "stream") {
		t.Fatalf("unexpected providers output:\n%s", out)
	}
}

func TestRunHTTPWithCustomOutputHeadersAndCookieFile(t *testing.T) {
	var mu sync.Mutex
	var gotUA, gotReferer, gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotUA = r.UserAgent()
		gotReferer = r.Header.Get("Referer")
		gotCookie = r.Header.Get("Cookie")
		mu.Unlock()
		_, _ = w.Write([]byte("cli-http-body"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	cookieFile := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(cookieFile, []byte("# comment\nSID=secret-cli-cookie\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := Run([]string{
		"-d", dir,
		"-o", "renamed.dat",
		"-c", "2",
		"--ua", "CustomCLI/1.0",
		"--referer", "https://ref.example/",
		"--cookie-file", cookieFile,
		"-q",
		srv.URL + "/orig.dat",
	}, &stdout, &stderr, RunConfig{ProgramName: "quickget-cli", NoSignals: true})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "secret-cli-cookie") {
		t.Fatal("cookie leaked to CLI output")
	}
	data, err := os.ReadFile(filepath.Join(dir, "renamed.dat"))
	if err != nil || string(data) != "cli-http-body" {
		t.Fatalf("downloaded content mismatch: %q %v", string(data), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotUA != "CustomCLI/1.0" || gotReferer != "https://ref.example/" || gotCookie != "SID=secret-cli-cookie" {
		t.Fatalf("headers mismatch: ua=%q ref=%q cookie=%q", gotUA, gotReferer, gotCookie)
	}
}

type mockCLIPan struct {
	originURL          string
	single             bool
	captchaURL         string
	captchaOnce        bool
	captchaOnResolve   bool
	resolveCaptchaOnce bool
	captchaKind        string
	mu                 sync.Mutex
	cleaned            []string
	gotCookie          string
	gotPwd             string
	gotVcode           string
	gotVcodeStr        string
	gotCaptchaKind     string
}

func (m *mockCLIPan) ID() string          { return "cli-mock-pan" }
func (m *mockCLIPan) DisplayName() string { return "模拟网盘" }
func (m *mockCLIPan) Matches(u string) bool {
	return strings.HasPrefix(u, "https://pan.cli-mock.example/s/")
}
func (m *mockCLIPan) DownloadUA() string  { return "MockPanUA/1.0" }
func (m *mockCLIPan) MaxPartSize() uint64 { return 0 }
func (m *mockCLIPan) CheckLogin(cookies, _ string) (core.AccountInfo, error) {
	return core.AccountInfo{LoggedIn: cookies != "", Speed: core.SpeedFull, Label: "SVIP"}, nil
}
func (m *mockCLIPan) Resolve(req core.NetdiskRequest, cookies, _ string) ([]core.ResolvedFile, error) {
	return nil, nil
}
func (m *mockCLIPan) Enumerate(ctx context.Context, req core.NetdiskRequest, cookies, ua string, onProgress func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	res, err := m.ProbeRoot(ctx, req, cookies, ua)
	if err != nil {
		return nil, err
	}
	if res.IsSingleFile() {
		return res, nil
	}
	var all []core.ShareEnumItem
	if err := m.StreamEnumerate(ctx, res, req, ua, func(batch []core.ShareEnumItem) {
		all = append(all, batch...)
	}, onProgress); err != nil {
		return nil, err
	}
	res.Files = all
	return res, nil
}
func (m *mockCLIPan) ProbeRoot(_ context.Context, req core.NetdiskRequest, cookies, _ string) (*core.ShareEnumResult, error) {
	m.mu.Lock()
	m.gotCookie = cookies
	if req.Sekey != nil {
		m.gotPwd = *req.Sekey
	}
	if req.Vcode != "" {
		m.gotVcode = req.Vcode
		m.gotVcodeStr = req.VcodeStr
		m.gotCaptchaKind = req.CaptchaKind
	}
	shouldCaptcha := m.captchaOnce && req.Vcode == ""
	if shouldCaptcha {
		m.captchaOnce = false
	}
	m.mu.Unlock()
	if shouldCaptcha {
		return nil, &core.CaptchaError{VcodeStr: "share-str", ImgURL: m.captchaURL, Kind: m.captchaKind, Err: errors.New("需要验证码")}
	}
	if m.single {
		return &core.ShareEnumResult{
			Provider:   m.ID(),
			ShareURL:   req.ShareURL,
			RootName:   "solo.txt",
			SingleFile: true,
			TotalSize:  4,
			Files:      []core.ShareEnumItem{{FsID: "s1", Name: "solo.txt", RelPath: "solo.txt", Size: 4}},
		}, nil
	}
	return &core.ShareEnumResult{
		Provider: m.ID(),
		ShareURL: req.ShareURL,
		RootName: "示例目录",
	}, nil
}
func (m *mockCLIPan) StreamEnumerate(_ context.Context, res *core.ShareEnumResult, _ core.NetdiskRequest, _ string, onBatch func([]core.ShareEnumItem), _ func(core.EnumProgress)) error {
	items := []core.ShareEnumItem{
		{FsID: "f1", Name: "a.txt", RelPath: "a.txt", Size: 5},
		{FsID: "f2", Name: "b.txt", RelPath: "sub/b.txt", Size: 6},
	}
	onBatch(items)
	res.Files = items
	res.TotalSize = 11
	return nil
}
func (m *mockCLIPan) PrepareSession(_ context.Context, req core.NetdiskRequest, _, _ string, _ map[string]string) (*core.ShareEnumResult, error) {
	return &core.ShareEnumResult{Provider: m.ID(), ShareURL: req.ShareURL}, nil
}
func (m *mockCLIPan) ResolveBatch(_ context.Context, sess *core.ShareEnumResult, items []core.ShareEnumItem, _ string) ([]core.ResolvedFile, error) {
	m.mu.Lock()
	if sess != nil && sess.Extra != nil {
		m.gotVcode = sess.Extra["vcode"]
		m.gotVcodeStr = sess.Extra["vcode_str"]
		m.gotCaptchaKind = sess.Extra["captcha_kind"]
	}
	shouldCaptcha := m.captchaOnResolve && m.resolveCaptchaOnce
	if shouldCaptcha {
		m.resolveCaptchaOnce = false
	}
	m.mu.Unlock()
	if shouldCaptcha {
		return nil, &core.CaptchaError{VcodeStr: "pan-str", ImgURL: m.captchaURL, Kind: m.captchaKind, Err: errors.New("需要验证码")}
	}
	out := make([]core.ResolvedFile, 0, len(items))
	for _, it := range items {
		out = append(out, core.ResolvedFile{
			Dlink:        m.originURL + "/" + it.FsID,
			Filename:     it.Name,
			RelPath:      it.RelPath,
			Size:         it.Size,
			FsID:         it.FsID,
			TransferPath: "tmp-" + it.FsID,
		})
	}
	return out, nil
}
func (m *mockCLIPan) CleanupTransfers(_ context.Context, _ string, paths []string) error {
	m.mu.Lock()
	m.cleaned = append(m.cleaned, paths...)
	m.mu.Unlock()
	return nil
}

func TestRunNetdiskListFolderAndSingleDownload(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/f1":
			_, _ = w.Write([]byte("alpha"))
		case "/f2":
			_, _ = w.Write([]byte("nested"))
		case "/s1":
			_, _ = w.Write([]byte("solo"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	plugin := &mockCLIPan{originURL: origin.URL}
	core.RegisterProvider(plugin)
	defer core.UnregisterProvider(plugin.ID())

	t.Setenv("QUICKGET_COOKIE", "TOKEN=env-cookie")

	// 1. --list 仅列出文件清单，不落盘。
	var stdout, stderr bytes.Buffer
	code := Run([]string{"--list", "--pwd", "xyz1", "-q", "https://pan.cli-mock.example/s/folder1"}, &stdout, &stderr, RunConfig{NoSignals: true})
	if code != 0 {
		t.Fatalf("--list failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "a.txt") || !strings.Contains(stdout.String(), "sub/b.txt") {
		t.Fatalf("unexpected --list output:\n%s", stdout.String())
	}
	if plugin.gotCookie != "TOKEN=env-cookie" || plugin.gotPwd != "xyz1" {
		t.Fatalf("cookie/pwd not passed: cookie=%q pwd=%q", plugin.gotCookie, plugin.gotPwd)
	}

	// 2. 文件夹聚合下载（边扫边下 + 保留子目录）。
	dir := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	code = Run([]string{"-d", dir, "-q", "https://pan.cli-mock.example/s/folder1"}, &stdout, &stderr, RunConfig{NoSignals: true})
	if code != 0 {
		t.Fatalf("folder download failed: code=%d stderr=%s", code, stderr.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "示例目录", "a.txt")); err != nil || string(b) != "alpha" {
		t.Fatalf("a.txt mismatch: %q %v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "示例目录", "sub", "b.txt")); err != nil || string(b) != "nested" {
		t.Fatalf("sub/b.txt mismatch: %q %v", string(b), err)
	}

	// 3. 单文件快路径 + 自动清理转存副本。
	plugin.single = true
	stdout.Reset()
	stderr.Reset()
	code = Run([]string{"-d", dir, "-o", "solo-custom.txt", "-q", "https://pan.cli-mock.example/s/solo1"}, &stdout, &stderr, RunConfig{NoSignals: true})
	if code != 0 {
		t.Fatalf("single download failed: code=%d stderr=%s", code, stderr.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "solo-custom.txt")); err != nil || string(b) != "solo" {
		t.Fatalf("solo-custom.txt mismatch: %q %v", string(b), err)
	}
	plugin.mu.Lock()
	cleaned := append([]string(nil), plugin.cleaned...)
	plugin.mu.Unlock()
	foundSoloCleanup := false
	for _, p := range cleaned {
		if p == "tmp-s1" {
			foundSoloCleanup = true
		}
	}
	if !foundSoloCleanup {
		t.Fatalf("expected tmp-s1 cleanup, got %v", cleaned)
	}
}

func TestRunNetdiskListPromptsCaptchaAndRetries(t *testing.T) {
	imageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("fake-png"))
	}))
	defer imageSrv.Close()

	plugin := &mockCLIPan{captchaURL: imageSrv.URL, captchaOnce: true, captchaKind: core.CaptchaKindShareVerify}
	core.RegisterProvider(plugin)
	defer core.UnregisterProvider(plugin.ID())

	var stdout, stderr bytes.Buffer
	code := Run([]string{"--list", "-q", "https://pan.cli-mock.example/s/captcha-list"}, &stdout, &stderr, RunConfig{
		NoSignals: true, CaptchaInput: strings.NewReader("ABCD\n"), CaptchaImageDir: t.TempDir(),
	})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "a.txt") || !strings.Contains(stderr.String(), "验证码图片已保存") {
		t.Fatalf("unexpected output stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if plugin.gotVcode != "ABCD" || plugin.gotVcodeStr != "share-str" || plugin.gotCaptchaKind != core.CaptchaKindShareVerify {
		t.Fatalf("captcha not forwarded: %+v", plugin)
	}
}

func TestRunNetdiskDownloadPromptsCaptchaAndRetries(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/s1" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("solo"))
	}))
	defer origin.Close()
	imageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("fake-png"))
	}))
	defer imageSrv.Close()

	plugin := &mockCLIPan{
		originURL: origin.URL, single: true, captchaURL: imageSrv.URL,
		captchaOnResolve: true, resolveCaptchaOnce: true, captchaKind: core.CaptchaKindShareDownload,
	}
	core.RegisterProvider(plugin)
	defer core.UnregisterProvider(plugin.ID())

	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"-d", dir, "-q", "https://pan.cli-mock.example/s/captcha-download"}, &stdout, &stderr, RunConfig{
		NoSignals: true, CaptchaInput: strings.NewReader("WXYZ\n"), CaptchaImageDir: t.TempDir(),
	})
	if code != 0 {
		t.Fatalf("code=%d stderr=%s", code, stderr.String())
	}
	if b, err := os.ReadFile(filepath.Join(dir, "solo.txt")); err != nil || string(b) != "solo" {
		t.Fatalf("download mismatch: %q %v", b, err)
	}
	if plugin.gotVcode != "WXYZ" || plugin.gotVcodeStr != "pan-str" || plugin.gotCaptchaKind != core.CaptchaKindShareDownload {
		t.Fatalf("captcha not forwarded: %+v", plugin)
	}
}
