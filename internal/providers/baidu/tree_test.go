package baidu

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

type baiduRoundTripFunc func(*http.Request) (*http.Response, error)

func (f baiduRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestBaiduProbeShareRootDoesNotRequireDownloadSignature(t *testing.T) {
	listCalls, signCalls := 0, 0
	transport := baiduRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/s/1probeFixture":
			body = `<script>window.yunData = {"bdstoken":"test-bdstoken-123456789"}</script>`
		case "/share/list":
			listCalls++
			body = `{"errno":0,"share_id":12,"uk":34,"list":[{"fs_id":56,"server_filename":"a.pdf","path":"/a.pdf","size":256,"isdir":0}]}`
		case "/share/tplconfig":
			signCalls++
			body = "<html>Unexpected login page</html>"
		default:
			t.Fatalf("unexpected request path %q", req.URL.Path)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	s := baiduSession{&core.HTTPClient{Client: &http.Client{Transport: transport}}}
	res, err := s.probeShareRoot(context.Background(), core.NetdiskRequest{
		ShareURL: "https://pan.baidu.com/s/1probeFixture",
	}, "")
	if err != nil || listCalls != 1 || signCalls != 0 {
		t.Fatalf("probe error = %v, list calls = %d, sign calls = %d", err, listCalls, signCalls)
	}
	if res.ShareID != "12" || res.UK != "34" {
		t.Fatalf("share ID = %q, UK = %q", res.ShareID, res.UK)
	}
}

func TestBaiduSignatureReusedAcrossBatchesAndRefreshedAfterRejection(t *testing.T) {
	browser := &core.BaiduShareSignature{
		Sign:      strings.Repeat("a", 40),
		Timestamp: strconv.FormatInt(time.Now().Unix()-60, 10),
	}
	refreshes := 0
	transport := baiduRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		refreshes++
		if req.URL.Path != "/share/tplconfig" {
			t.Fatalf("unexpected request path %q", req.URL.Path)
		}
		body := `{"errno":0,"result":{"sign":"refreshed","timestamp":1700000000}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	s := baiduSession{&core.HTTPClient{Client: &http.Client{Transport: transport}}}
	initial := baiduState{TplSurl: "1fixture", signCache: newBaiduSignCache(browser)}
	first, second := initial, initial
	if err := s.ensureFreshSign(context.Background(), &first); err != nil {
		t.Fatal(err)
	}
	if first.Sign != browser.Sign || first.Timestamp != browser.Timestamp || refreshes != 0 {
		t.Fatal("existing browser signature was not reused")
	}
	first.SignAt = 0
	for _, sess := range []*baiduState{&first, &second} {
		if err := s.ensureFreshSign(context.Background(), sess); err != nil {
			t.Fatal(err)
		}
		if sess.Sign != "refreshed" || refreshes != 1 {
			t.Fatalf("signature = %q, refresh calls = %d", sess.Sign, refreshes)
		}
	}
}

func TestBaiduResolveBatchReturnsRejectionWithoutTransfer(t *testing.T) {
	calls := 0
	s := baiduSession{&core.HTTPClient{Client: &http.Client{Transport: baiduRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.URL.Path != "/api/sharedownload" {
			t.Fatalf("unexpected request after share failure: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"errno":-6}`))}, nil
	})}}}
	res := &core.ShareEnumResult{State: baiduState{
		ShareURL: "https://pan.baidu.com/s/1fixture",
		ShareID:  "1", UK: "2", Cookies: "BDUSS=sample",
		Sign: "sample", Timestamp: "1700000000", SignAt: time.Now().Unix(),
	}}
	_, err := s.resolveBatch(context.Background(), res, []core.ShareEnumItem{{FsID: "3"}})
	if err == nil || !strings.Contains(err.Error(), BaiduErrnoMessage(-6)) || calls != 1 {
		t.Fatalf("resolve error = %v, requests = %d", err, calls)
	}
}

func TestExtractBaiduHashDir(t *testing.T) {
	cases := map[string]string{
		"https://pan.baidu.com/s/1AbcDefGhiJklMnoPqrStu?pwd=xxxx#list/path=%2F&vmode=list":                                                                            "",
		"https://pan.baidu.com/s/1AbcDefGhiJklMnoPqrStu?pwd=xxxx#list/path=%2F%E7%A4%BA%E4%BE%8B%E8%B5%84%E6%96%99%2F%E9%A1%B9%E7%9B%AE%E6%96%87%E6%A1%A3&vmode=list": "/示例资料/项目文档",
		"https://pan.baidu.com/s/1AbcDefGhiJklMnoPqrStu?pwd=xxxx":                                                                                                     "",
	}
	for in, want := range cases {
		if got := ExtractBaiduHashDir(in); got != want {
			t.Errorf("ExtractBaiduHashDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeShareRelPathsSingleFolder(t *testing.T) {
	items := []core.ShareEnumItem{
		{FsID: "1", Name: "guide.pdf", ServerPath: "/示例资料/项目文档/guide.pdf", Size: 100},
		{FsID: "2", Name: "manual.pdf", ServerPath: "/示例资料/项目文档/源码示例/manual.pdf", Size: 200},
		{FsID: "3", Name: "第二版.zip", ServerPath: "/示例资料/项目文档/源码示例/第二版.zip", Size: 300},
	}
	root, got := NormalizeShareRelPaths(items, "/示例资料/项目文档")
	if root != "项目文档" {
		t.Fatalf("root = %q, want 项目文档", root)
	}
	wantRel := []string{"guide.pdf", "源码示例/manual.pdf", "源码示例/第二版.zip"}
	for i, w := range wantRel {
		if got[i].RelPath != w {
			t.Errorf("item[%d].RelPath = %q, want %q", i, got[i].RelPath, w)
		}
	}
}

func TestNormalizeShareRelPathsSanitizeAndDedupe(t *testing.T) {
	items := []core.ShareEnumItem{
		{FsID: "1", Name: "a:b.txt", ServerPath: "/root/sub/a:b.txt", Size: 10},
		{FsID: "2", Name: "a?b.txt", ServerPath: "/root/sub/a?b.txt", Size: 20},
		{FsID: "3", Name: "A_B.TXT", ServerPath: "/root/sub/A_B.TXT", Size: 30},
		{FsID: "4", Name: "evil.txt", ServerPath: "/root/../sub/evil.txt", Size: 40},
	}
	root, got := NormalizeShareRelPaths(items, "root")
	if root == "" {
		t.Fatal("empty root")
	}
	seen := map[string]bool{}
	for i, it := range got {
		if _, ok := core.SafeRelative(it.RelPath); !ok {
			t.Fatalf("item[%d] unsafe relPath: %q", i, it.RelPath)
		}
		if seen[it.RelPath] {
			t.Fatalf("duplicate relPath: %q", it.RelPath)
		}
		seen[it.RelPath] = true
	}
	if got[0].RelPath == got[1].RelPath {
		t.Fatalf("sanitized collision not deduped: %q", got[0].RelPath)
	}
}

func TestBaiduParseRawItemsPreservesDirContext(t *testing.T) {
	raw := `{"errno":0,"list":[` +
		`{"fs_id":1000000000000001,"isdir":1,"isenum":1,"path":"/示例资料/项目文档","server_filename":"项目文档","size":0,"context":"uk=1&primaryid=2&fid_list=[1000000000000001]&islist=1&token=abc","dlink":"&clienttype=0"},` +
		`{"fs_id":1000000000000002,"isdir":0,"isenum":0,"path":"/示例资料/项目文档/a.pdf","server_filename":"a.pdf","size":1048576,"md5":"01234567","dlink":"https://d.pcs.baidu.com/file/01234567?rt=sh"}]}`
	items, err := BaiduParseRawResponse(raw)
	if err != nil || len(items) != 2 {
		t.Fatalf("got %+v %v", items, err)
	}
	if !items[0].IsDir || !items[0].IsEnum || items[0].Context == "" || items[0].Path != "/示例资料/项目文档" {
		t.Fatalf("dir item mismatch: %+v", items[0])
	}
	if items[1].IsDir || items[1].FsID != "1000000000000002" || items[1].MD5 != "01234567" {
		t.Fatalf("file item mismatch: %+v", items[1])
	}
	resolved, err := BaiduRawItemsToResolved(items)
	if err != nil || len(resolved) != 1 || resolved[0].FsID != "1000000000000002" || resolved[0].Filename != "a.pdf" {
		t.Fatalf("resolved mismatch: %+v %v", resolved, err)
	}
}

func TestDeriveRootAndStreamNormalize(t *testing.T) {
	prefix, root := deriveShareRootAndPrefix("", "/示例资料/项目文档", []ShareFile{
		{FsID: "1", Name: "项目文档", Path: "/示例资料/项目文档", IsDir: true},
	})
	if prefix != "/示例资料/项目文档" || root != "项目文档" {
		t.Fatalf("got prefix=%q root=%q", prefix, root)
	}
	used := map[string]int{}
	a := normalizeStreamItem(core.ShareEnumItem{FsID: "10", Name: "a.pdf", ServerPath: "/示例资料/项目文档/a.pdf"}, prefix, used)
	b := normalizeStreamItem(core.ShareEnumItem{FsID: "11", Name: "b.zip", ServerPath: "/示例资料/项目文档/子目录/b.zip"}, prefix, used)
	c := normalizeStreamItem(core.ShareEnumItem{FsID: "12", Name: "A.PDF", ServerPath: "/示例资料/项目文档/A.PDF"}, prefix, used)
	if a.RelPath != "a.pdf" || b.RelPath != "子目录/b.zip" || c.RelPath != "A (2).PDF" {
		t.Fatalf("got %q %q %q", a.RelPath, b.RelPath, c.RelPath)
	}
}

func TestCleanOrphanTransferDirs(t *testing.T) {
	got := CleanOrphanTransferDirs([]string{
		"/QuickGet/tmp/abcd1234/a.pdf",
		"/QuickGet/tmp/abcd1234/b.zip",
		"/QuickGet/tmp/ef567890/c.pdf",
	})
	if len(got) != 2 || got[0] != "/QuickGet/tmp/abcd1234" || got[1] != "/QuickGet/tmp/ef567890" {
		t.Fatalf("got %v", got)
	}
}

func TestBaiduDirectURLRuleRegistered(t *testing.T) {
	ua, part, ok := core.MatchDirectURLRule("https://d.pcs.baidu.com/file/demo?bkt=1")
	if !ok || ua != BaiduPCSUA || part != BaiduPCSPartSize {
		t.Fatalf("MatchDirectURLRule mismatch: ok=%v ua=%q part=%d", ok, ua, part)
	}
}

func TestBaiduShareAccessPrefersCookieBDCLNDOverExtractionCode(t *testing.T) {
	extractionCode := "x1y2"
	cookies := "BDUSS=secret; BDCLND=ZnJlc2g%3D; STOKEN=token"
	sekey, pwd, fromBDCLND := baiduShareAccess(cookies, "https://pan.baidu.com/s/1abc", &extractionCode)
	if sekey != "ZnJlc2g=" || pwd != "x1y2" || !fromBDCLND {
		t.Fatalf("got sekey=%q pwd=%q fromBDCLND=%v", sekey, pwd, fromBDCLND)
	}

	sekey, pwd, fromBDCLND = baiduShareAccess("BDUSS=secret", shareURL, nil)
	if sekey != "" || pwd != "xxxx" || fromBDCLND {
		t.Fatalf("got sekey=%q pwd=%q fromBDCLND=%v", sekey, pwd, fromBDCLND)
	}
}

func TestBaiduVerifyAnswersRouteByCaptchaKind(t *testing.T) {
	req := core.NetdiskRequest{Vcode: "ABCD", VcodeStr: "challenge", CaptchaKind: core.CaptchaKindShareDownload}
	if vcode, vcodeStr := baiduVerifyAnswers(req); vcode != "" || vcodeStr != "" {
		t.Fatalf("sharedownload captcha leaked into share/verify: %q %q", vcode, vcodeStr)
	}
	baiduClearConsumedVerifyAnswer(&req)
	if req.Vcode != "ABCD" || req.VcodeStr != "challenge" {
		t.Fatalf("sharedownload captcha was cleared: %+v", req)
	}

	req.CaptchaKind = core.CaptchaKindShareVerify
	if vcode, vcodeStr := baiduVerifyAnswers(req); vcode != "ABCD" || vcodeStr != "challenge" {
		t.Fatalf("share/verify captcha not routed: %q %q", vcode, vcodeStr)
	}
	baiduClearConsumedVerifyAnswer(&req)
	if req.Vcode != "" || req.VcodeStr != "" {
		t.Fatalf("consumed share/verify captcha not cleared: %+v", req)
	}
}

func TestBaiduShareAccessErrorOnlyMatchesCredentialFailures(t *testing.T) {
	for _, errno := range []int64{-9, -12, -33, 105} {
		if !isBaiduShareAccessError(BaiduErrnoError(errno)) {
			t.Errorf("errno %d should trigger BDCLND refresh", errno)
		}
	}
	for _, errno := range []int64{-6, -20, -62, 2} {
		if isBaiduShareAccessError(BaiduErrnoError(errno)) {
			t.Errorf("errno %d should not trigger BDCLND refresh", errno)
		}
	}
}

func TestDedupeBaiduCookiesKeepsLastValue(t *testing.T) {
	got := dedupeBaiduCookies("BAIDUID=a; STOKEN=old; BDUSS=b; STOKEN=new")
	if strings.Contains(got, "STOKEN=old") || !strings.Contains(got, "STOKEN=new") || strings.Count(got, "STOKEN=") != 1 {
		t.Fatalf("duplicate STOKEN should collapse to the latter value: %q", got)
	}
	selected := SelectBaiduCookies("BAIDUID=a; STOKEN=old; BDUSS=b; STOKEN=new")
	if strings.Count(selected, "STOKEN=") != 1 || !strings.Contains(selected, "STOKEN=new") {
		t.Fatalf("SelectBaiduCookies should not emit duplicate STOKEN: %q", selected)
	}
}

func TestNormalizeBaiduBFESSCookiesKeepsPairOrDropsSingleton(t *testing.T) {
	if got := normalizeBaiduBFESSCookies("BAIDUID=a; BDUSS=b; BDUSS_BFESS=bb"); strings.Contains(got, "BFESS") {
		t.Fatalf("singleton BDUSS_BFESS should be dropped: %q", got)
	}
	pair := "BAIDUID=a; BAIDUID_BFESS=aa; BDUSS=b; BDUSS_BFESS=bb"
	if got := normalizeBaiduBFESSCookies(pair); got != pair {
		t.Fatalf("complete BFESS pair should be kept: %q", got)
	}
	merged := mergeBaiduJarCookies("BAIDUID=a; BDUSS=b", []*http.Cookie{{Name: "BDUSS_BFESS", Value: "bb"}})
	if strings.Contains(merged, "BFESS") {
		t.Fatalf("jar-created singleton should be normalized away: %q", merged)
	}
}

func TestMergeBaiduJarCookiesRefreshesSessionCookies(t *testing.T) {
	got := mergeBaiduJarCookies("BDUSS=old; STOKEN=stale", []*http.Cookie{
		{Name: "STOKEN", Value: "fresh"},
		{Name: "BDCLND", Value: "randsk"},
	})
	if got != "BDUSS=old; STOKEN=fresh; BDCLND=randsk" {
		t.Fatalf("got %q", got)
	}
	if !baiduCookieNamed(got, "STOKEN") || baiduCookieNamed(got, "PANWEB") {
		t.Fatalf("cookie lookup mismatch for %q", got)
	}
}

func TestResolveViaTopDirsRemembersFailedDirsAndFallsBack(t *testing.T) {
	var topDirCalls int
	var leafCalls int
	s := baiduSession{&core.HTTPClient{Client: &http.Client{Transport: baiduRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		bodyStr := string(raw)
		if strings.Contains(bodyStr, "path_list") {
			topDirCalls++
			// 模拟整树换链失败（非致命 errno=2），应退回叶子批且记住 /docs 失败目录。
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"errno":2,"show_msg":"too many files"}`)), Request: req}, nil
		}
		leafCalls++
		if strings.Contains(bodyStr, "101") {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"errno":0,"list":[{"fs_id":101,"server_filename":"a.txt","size":10,"dlink":"https://d.pcs.baidu.com/file/a"}]}`)), Request: req}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"errno":0,"list":[{"fs_id":102,"server_filename":"b.txt","size":20,"dlink":"https://d.pcs.baidu.com/file/b"}]}`)), Request: req}, nil
	})}}}

	res := &core.ShareEnumResult{State: baiduState{
		ShareURL:      "https://pan.baidu.com/s/1fixture",
		ShareID:       "1",
		UK:            "2",
		Cookies:       "BDUSS=sample",
		Sign:          "sample",
		Timestamp:     "1700000000",
		SignAt:        time.Now().Unix(),
		failedTopDirs: newBaiduFailedTopDirs(),
		TopFiles: []ShareFile{
			{FsID: "10", Name: "docs", Path: "/docs", IsDir: true},
		},
	}}

	// 第一批：整树失败 1 次后退回叶子批，且记住 /docs 失败。
	files1, err := s.resolveBatch(context.Background(), res, []core.ShareEnumItem{
		{FsID: "101", Name: "a.txt", RelPath: "a.txt", ServerPath: "/docs/a.txt", Size: 10},
	})
	if err != nil || len(files1) != 1 || topDirCalls != 1 || leafCalls != 1 {
		t.Fatalf("batch1: files=%+v err=%v topDirCalls=%d leafCalls=%d", files1, err, topDirCalls, leafCalls)
	}

	// 第二批：同一 /docs 下的其他文件直接走叶子批，不再重复试错整树接口。
	files2, err := s.resolveBatch(context.Background(), res, []core.ShareEnumItem{
		{FsID: "102", Name: "b.txt", RelPath: "b.txt", ServerPath: "/docs/b.txt", Size: 20},
	})
	if err != nil || len(files2) != 1 || topDirCalls != 1 || leafCalls != 2 {
		t.Fatalf("batch2: files=%+v err=%v topDirCalls=%d leafCalls=%d", files2, err, topDirCalls, leafCalls)
	}
}

func TestTransferShareFilesBatchMapsResponses(t *testing.T) {
	var gotBody string
	transport := baiduRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/share/transfer" {
			t.Fatalf("unexpected request path %q", req.URL.Path)
		}
		b, _ := io.ReadAll(req.Body)
		gotBody = string(b)
		body := `{"errno":0,"extra":{"list":[
			{"from_fs_id":"11","to":"/QuickGet/tmp/x/a.bin"},
			{"from_fs_id":"22","to":"/QuickGet/tmp/x/b.bin"}
		]}}`
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	s := baiduSession{&core.HTTPClient{Client: &http.Client{Transport: transport}}}
	sess := &baiduState{
		ShareURL: "https://pan.baidu.com/s/1fixture", ShareID: "1", UK: "2",
		Cookies: "BDUSS=sample", Bdstoken: "token",
	}
	got, err := s.transferShareFiles(context.Background(), sess, []string{"11", "22"}, "/QuickGet/tmp/x")
	if err != nil {
		t.Fatal(err)
	}
	if got["11"] != "/QuickGet/tmp/x/a.bin" || got["22"] != "/QuickGet/tmp/x/b.bin" {
		t.Fatalf("unexpected transfer map: %+v", got)
	}
	if !strings.Contains(gotBody, "fsidlist=%5B%2211%22%2C%2222%22%5D") {
		t.Fatalf("fsidlist was not batched: %s", gotBody)
	}
}
