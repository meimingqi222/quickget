package core

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const shareURL = "https://pan.baidu.com/s/1AbcDefGhiJklMnoPqrStu?pwd=xxxx"

func mustJSON(t *testing.T, text string) map[string]any {
	t.Helper()
	v, err := decodeJSON(text)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSurlParsingMatchesHAR(t *testing.T) {
	cases := map[string][2]string{
		shareURL: {"1AbcDefGhiJklMnoPqrStu", "AbcDefGhiJklMnoPqrStu"},
		"https://pan.baidu.com/share/init?surl=AbcDefGhiJklMnoPqrStu": {"1AbcDefGhiJklMnoPqrStu", "AbcDefGhiJklMnoPqrStu"},
		"https://pan.baidu.com/s/1S_iAIOiM2qx2jD5XIQ2dug":             {"1S_iAIOiM2qx2jD5XIQ2dug", "S_iAIOiM2qx2jD5XIQ2dug"},
		"https://pan.baidu.com/s/5PxjCBRi1-R3wUh6Ahyy9dg":             {"5PxjCBRi1-R3wUh6Ahyy9dg", "PxjCBRi1-R3wUh6Ahyy9dg"},
	}
	for in, want := range cases {
		id, short, err := ParseBaiduSurls(in)
		if err != nil || id != want[0] || short != want[1] {
			t.Errorf("%s -> %s %s %v", in, id, short, err)
		}
	}
	if _, _, err := ParseBaiduSurls("https://pan.baidu.com/disk/main"); err == nil {
		t.Error("non-share path accepted")
	}
}

func TestBDCLNDDecodeMatchesSekeyInHAR(t *testing.T) {
	if s, ok := BDCLNDFromCookies("BAIDUID=x; BDCLND=ZmFrZXNla2V5MTIzNDU2Nzg5MA%3D%3D; STOKEN=y"); !ok || s != "ZmFrZXNla2V5MTIzNDU2Nzg5MA==" {
		t.Fatalf("got %q", s)
	}
	if _, ok := BDCLNDFromCookies("BDUSS=abc"); ok {
		t.Fatal("phantom BDCLND")
	}
}

func TestSelectCookiesKeepsLoginAndShareTokens(t *testing.T) {
	kept := SelectBaiduCookies("BAIDUID=x; __bid_n=drop; BDUSS=secret; BDCLND=k%3D; Hm_lpvt_x=1; STOKEN=t")
	for _, want := range []string{"BDUSS=secret", "BDCLND=k%3D", "STOKEN=t", "BAIDUID=x"} {
		if !strings.Contains(kept, want) {
			t.Errorf("missing %s in %s", want, kept)
		}
	}
	if strings.Contains(kept, "__bid_n") || strings.Contains(kept, "Hm_lpvt") {
		t.Errorf("kept tracking cookies: %s", kept)
	}
}

func TestParsesTplconfigLikeHAR(t *testing.T) {
	sign, ts, err := ParseTplconfig(mustJSON(t, `{"errno":0,"request_id":1,"data":{"timestamp":1700000000,"sign":"0123456789abcdef0123456789abcdef01234567"}}`))
	if err != nil || sign != "0123456789abcdef0123456789abcdef01234567" || ts != "1700000000" {
		t.Fatalf("%s %s %v", sign, ts, err)
	}
	if _, _, err := ParseTplconfig(mustJSON(t, `{"errno":-12}`)); err == nil {
		t.Fatal("errno ignored")
	}
}

func TestParsesShareListLikeHAR(t *testing.T) {
	info, err := ParseShareList(mustJSON(t, `{"errno":0,"title":"/DemoApp/test.zip",
		"list":[{"category":"6","fs_id":"123456789012345","isdir":"0","path":"/a/b.zip","server_filename":"test.zip","size":"147690113"},
		        {"fs_id":"999","isdir":"1","server_filename":"目录","size":"0"}],
		"share_id":10000000001,"uk":1000000001,"cur_total":202}`))
	if err != nil {
		t.Fatal(err)
	}
	if info.ShareID != "10000000001" || info.UK != "1000000001" || info.Title != "DemoApp/test.zip" || len(info.Files) != 2 {
		t.Fatalf("got %+v", info)
	}
	if info.Files[0].IsDir || info.Files[0].Size != 147_690_113 || !info.Files[1].IsDir {
		t.Fatalf("got %+v", info.Files)
	}
	if info.Files[0].Path != "/a/b.zip" {
		t.Fatalf("path not kept: %+v", info.Files[0])
	}
	if info.CurTotal != 202 {
		t.Fatalf("cur_total=%d", info.CurTotal)
	}
}

func TestBodyShapeMatchesWorkingCombination(t *testing.T) {
	body, err := BaiduFormBody("1700000000", "1000000001", "10000000001", []string{"123456789012345"}, "ZmFrZXNla2V5MTIzNDU2Nzg5MA==")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(body, "encrypt=0&type=nolimit&product=share&timestamp=1700000000&uk=1000000001&primaryid=10000000001&fid_list=%5B123456789012345%5D") {
		t.Fatalf("got %s", body)
	}
	if !strings.Contains(body, "&extra=%7B%22sekey%22%3A%22ZmFrZXNla2V5MTIzNDU2Nzg5MA%3D%3D%22%7D") {
		t.Fatalf("extra encoding differs from capture: %s", body)
	}
	if open, _ := BaiduFormBody("1700000000", "1000000001", "10000000001", []string{"123"}, ""); strings.Contains(open, "extra") {
		t.Fatalf("no-password share must not send extra: %s", open)
	}
	if _, err := BaiduFormBody("1700000000", "uk", "pid", []string{"abc"}, ""); err == nil || err.Error() != "无效的文件 id：abc" {
		t.Fatalf("got %v", err)
	}
	if _, err := BaiduFormBody("1700000000", "uk", "pid", nil, ""); err == nil || err.Error() != "没有可下载的文件" {
		t.Fatalf("got %v", err)
	}
}

func TestQueryCarriesSignPair(t *testing.T) {
	if got := BaiduRequestQuery("0123456789abcdef0123456789abcdef01234567", "1700000000"); got != "app_id=250528&channel=chunlei&clienttype=0&web=1&sign=0123456789abcdef0123456789abcdef01234567&timestamp=1700000000" {
		t.Fatalf("got %s", got)
	}
	full := baiduRequestQueryFull("s", "1", "tok", "bG9n", "ABCDEF0123456789ABCDEF0123456789")
	for _, want := range []string{"&bdstoken=tok", "&logid=bG9n", "&jsToken=ABCDEF0123456789ABCDEF0123456789"} {
		if !strings.Contains(full, want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestExtractsJSTokenFromSharePageHTML(t *testing.T) {
	encoded := "decodeURIComponent('function%20fn%28a%29%7Bwindow.jsToken%20%3D%20a%7D%3B" +
		"fn%28%22ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF01%22')"
	if got, _ := ExtractJSToken(encoded); got != "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF01" {
		t.Fatalf("got %s", got)
	}
	if got, _ := ExtractJSToken(`fn("DEADBEEFDEADBEEFDEADBEEFDEADBEEF")`); got != "DEADBEEFDEADBEEFDEADBEEFDEADBEEF" {
		t.Fatalf("got %s", got)
	}
	if _, ok := ExtractJSToken("<html>no token</html>"); ok {
		t.Fatal("phantom token")
	}
	if got, _ := LogidFromCookies("BAIDUID=abc:FG=1; BDUSS=x"); got != "YWJjOkZHPTE=" {
		t.Fatalf("got %s", got)
	}
}

func TestParsesPlaintextDlinkList(t *testing.T) {
	files, err := BaiduParseResponse(`{"errno":0,"request_id":1,"server_time":1700000000,"list":[` +
		`{"fs_id":123456789012345,"isdir":0,"server_filename":"演示.zip","size":147690113,"dlink":"https://d.pcs.baidu.com/file/a?fid=x&sig=y"}]}`)
	if err != nil || len(files) != 1 {
		t.Fatal(err)
	}
	if files[0].Filename != "演示.zip" || files[0].Size != 147_690_113 || files[0].Dlink != "https://d.pcs.baidu.com/file/a?fid=x&sig=y" {
		t.Fatalf("got %+v", files[0])
	}
	if files[0].FsID != "123456789012345" {
		t.Fatalf("fs_id not kept: %+v", files[0])
	}
	if !files[0].NeedsCookies {
		t.Fatalf("sharedownload dlink must carry session cookies: %+v", files[0])
	}
}

func TestSharedownloadCookiesStayOnBaiduHosts(t *testing.T) {
	files, err := BaiduParseResponse(`{"errno":0,"list":[{"dlink":"https://evilbaidu.com/file/a"}]}`)
	if err != nil || len(files) != 1 {
		t.Fatal(err)
	}
	if files[0].NeedsCookies {
		t.Fatalf("non-baidu host must not receive credentials: %+v", files[0])
	}
	if !baiduCredentialURL("https://d.pcs.baidu.com/file/a") || baiduCredentialURL("https://baidu.com.evil.example/file/a") {
		t.Fatal("baidu credential host boundary mismatch")
	}
}

func TestUnescapesAmpEntitiesAndFallsBackToPathName(t *testing.T) {
	files, err := BaiduParseResponse(`{"errno":0,"list":[{"dlink":"https://x.d.baiduce.com/a%20b.zip?b=1&amp;c=2"}]}`)
	if err != nil || files[0].Dlink != "https://x.d.baiduce.com/a%20b.zip?b=1&c=2" || files[0].Filename != "a b.zip" {
		t.Fatalf("got %+v %v", files, err)
	}
}

func TestSkipsDirEntriesAndMissingDlinks(t *testing.T) {
	files, err := BaiduParseResponse(`{"errno":0,"list":[{"isdir":1,"server_filename":"目录","size":0,"dlink":""},{"server_filename":"a.zip","size":"3","dlink":"https://d/a"}]}`)
	if err != nil || len(files) != 1 || files[0].Filename != "a.zip" || files[0].Size != 3 {
		t.Fatalf("got %+v %v", files, err)
	}
}

func TestSelectShareFilesExpandsDirectories(t *testing.T) {
	entries := []ShareFile{
		{FsID: "1", Name: "资料", RelPath: "资料", IsDir: true},
		{FsID: "2", Name: "a.txt", RelPath: "资料/a.txt", Size: 3},
		{FsID: "3", Name: "b.zip", RelPath: "b.zip", Size: 9},
	}
	all := selectShareFiles(entries, nil)
	if len(all) != 2 || all[0].FsID != "2" || all[1].FsID != "3" {
		t.Fatalf("all=%+v", all)
	}
	selected := selectShareFiles(entries, []string{"1"})
	if len(selected) != 1 || selected[0].FsID != "2" {
		t.Fatalf("selected=%+v", selected)
	}
	direct := selectShareFiles(entries, []string{"3"})
	if len(direct) != 1 || direct[0].FsID != "3" {
		t.Fatalf("direct=%+v", direct)
	}
}

func TestApplyShareFileMetadataKeepsRelativePath(t *testing.T) {
	files := []ResolvedFile{{FsID: "2", Filename: "a.txt", Dlink: "https://d/a"}}
	applyShareFileMetadata(files, []ShareFile{{FsID: "2", Name: "a.txt", RelPath: "资料/a.txt", Size: 3}})
	if files[0].RelativePath != "资料/a.txt" || files[0].Size != 3 || files[0].LocalName() != "资料/a.txt" {
		t.Fatalf("got %+v", files[0])
	}
}

func TestListShareRecursivePaginatesLargeFolder(t *testing.T) {
	oldHost := baiduHost
	defer func() { baiduHost = oldHost }()

	const total = 205
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/share/list" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if q.Get("root") == "1" {
			fmt.Fprint(w, `{"errno":0,"share_id":11,"uk":22,"cur_total":1,"list":[{"fs_id":"1","isdir":"1","server_filename":"root","path":"/root","size":"0"}]}`)
			return
		}
		if q.Get("dir") != "/root" {
			fmt.Fprint(w, `{"errno":-9}`)
			return
		}
		page, _ := strconv.Atoi(q.Get("page"))
		if page < 1 {
			page = 1
		}
		start := (page - 1) * baiduSharePageSize
		var items strings.Builder
		for i := start; i < total && i < start+baiduSharePageSize; i++ {
			if items.Len() > 0 {
				items.WriteByte(',')
			}
			fmt.Fprintf(&items, `{"fs_id":"%d","isdir":"0","server_filename":"f%03d.txt","path":"/root/f%03d.txt","size":"%d"}`, 1000+i, i, i, i)
		}
		fmt.Fprintf(w, `{"errno":0,"share_id":11,"uk":22,"cur_total":%d,"list":[%s]}`, total, items.String())
	}))
	defer server.Close()
	baiduHost = server.URL

	client, err := NewHTTPClient("test", "")
	if err != nil {
		t.Fatal(err)
	}
	info, entries, err := (baiduSession{client}).listShareRecursive(shareListParams{shorturl: "abc", referer: server.URL + "/s/1abc"})
	if err != nil {
		t.Fatal(err)
	}
	if info.ShareID != "11" || info.UK != "22" {
		t.Fatalf("info=%+v", info)
	}
	var leaves []ShareFile
	for _, f := range entries {
		if !f.IsDir {
			leaves = append(leaves, f)
		}
	}
	if len(entries) != total+1 || len(leaves) != total {
		t.Fatalf("entries=%d leaves=%d", len(entries), len(leaves))
	}
	if leaves[0].RelPath != "root/f000.txt" || leaves[total-1].RelPath != "root/f204.txt" {
		t.Fatalf("first=%q last=%q", leaves[0].RelPath, leaves[total-1].RelPath)
	}
}

func TestErrnoMapsToReadableText(t *testing.T) {
	if BaiduErrnoMessage(-62) != "触发风控：请在浏览器里刷新该分享页完成验证后重试" || BaiduErrnoMessage(-12) != "该分享已被取消或删除" || BaiduErrnoMessage(999) != "百度网盘返回错误码 999" {
		t.Fatal("errno text mismatch")
	}
	if _, err := BaiduParseResponse(`{"errno":-33}`); err == nil || !strings.Contains(err.Error(), "提取码") {
		t.Fatalf("got %v", err)
	}
}

func TestNonJSONResponseIsRejected(t *testing.T) {
	for _, s := range []string{"<html>login</html>", "", `{"no_errno":1}`} {
		if _, err := BaiduParseResponse(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestEncryptedListWithoutReverseFailsGracefully(t *testing.T) {
	if currentBaiduReverse() != nil {
		t.Skip("reverse module registered")
	}
	if _, err := BaiduParseResponse(`{"errno":0,"list":"lcLSYqsqWZI7U5ba=="}`); err == nil {
		t.Fatal("ciphertext accepted")
	}
	if _, err := BaiduParseResponse(`{"errno":0,"list":""}`); err == nil {
		t.Fatal("empty list accepted")
	}
}

func TestParsesTransferAndOwnDlinkShapes(t *testing.T) {
	dest, err := parseTransferDest(mustJSON(t, `{"errno":0,"extra":{"list":[{"from_fs_id":123456789012345,"to_fs_id":111,"to":"/QuickGet/a.zip"}]}}`))
	if err != nil || dest[0] != (transferred{"123456789012345", "111", "/QuickGet/a.zip"}) {
		t.Fatalf("got %+v %v", dest, err)
	}
	if _, err := parseTransferDest(mustJSON(t, `{"errno":0,"info":[{"fsid":"111","path":"/share/a.zip"}]}`)); err == nil {
		t.Fatal("share-side info.fsid must not count as transfer target")
	}
	files, _ := parseOwnDlinks(mustJSON(t, `{"errno":0,"info":[{"dlink":"https://d.pcs.baidu.com/file/a","server_filename":"a.zip","size":9}]}`))
	if files[0].Filename != "a.zip" || files[0].Size != 9 {
		t.Fatalf("got %+v", files)
	}
	files, _ = parseOwnDlinks(mustJSON(t, `{"errno":0,"dlink":[{"dlink":"https://d/x","filename":"x.bin","size":"2"}]}`))
	if files[0].Filename != "x.bin" || files[0].Size != 2 {
		t.Fatalf("got %+v", files)
	}
}

func TestRecognizesShareURLsOnly(t *testing.T) {
	if !IsBaiduShareURL(shareURL) || !IsBaiduShareURL("https://pan.baidu.com/share/init?surl=abcDEF") {
		t.Fatal("share url rejected")
	}
	if IsBaiduShareURL("https://pan.baidu.com/disk/main") || IsBaiduShareURL("https://evil.com/s/abc") {
		t.Fatal("non-share url accepted")
	}
}

func TestMembershipMapping(t *testing.T) {
	svip := ParseMembership(mustJSON(t, `{"error_code":0,"current_product":{"cluster":"vip","detail_cluster":"svip","product_type":"vip2_1y_auto"},"level_info":{"current_level":6}}`))
	if svip != (AccountInfo{true, SpeedFull, "SVIP"}) {
		t.Fatalf("got %+v", svip)
	}
	if guest := ParseMembership(mustJSON(t, `{"error_code":31045,"error_msg":"user not found"}`)); guest != (AccountInfo{false, SpeedThrottled, ""}) {
		t.Fatalf("got %+v", guest)
	}
	if free := ParseMembership(mustJSON(t, `{"error_code":0,"current_product":null}`)); free.Speed != SpeedThrottled {
		t.Fatalf("got %+v", free)
	}
	if vip := ParseMembership(mustJSON(t, `{"error_code":0,"current_product":{"detail_cluster":"vip"}}`)); vip != (AccountInfo{true, SpeedBoosted, "会员"}) {
		t.Fatalf("got %+v", vip)
	}
}

func TestBDUSSDetectionShortCircuitsGuestCheck(t *testing.T) {
	if !HasBDUSS("BAIDUID=x; BDUSS=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; STOKEN=y") || HasBDUSS("BAIDUID=x; STOKEN=y") || HasBDUSS("BDUSS=short") {
		t.Fatal("BDUSS detection wrong")
	}
	if acct, err := BaiduCheckLogin("BAIDUID=x", "ua"); err != nil || acct != (AccountInfo{false, SpeedThrottled, ""}) {
		t.Fatalf("got %+v %v", acct, err)
	}
}

func TestResolveRejectsNonShareURLsBeforeNetwork(t *testing.T) {
	_, err := Baidu{}.Resolve(NetdiskRequest{ShareURL: "https://example.com/file.zip"}, "", "ua")
	if err == nil || !strings.Contains(err.Error(), "不是百度网盘分享链接") {
		t.Fatalf("got %v", err)
	}
}

func TestProviderRegistry(t *testing.T) {
	p, ok := FindProvider("", "https://pan.baidu.com/s/1AbcDefGhiJklMnoPqrStu")
	if !ok || p.ID() != "baidu" || p.DisplayName() != "百度网盘" || p.DownloadUA() != BaiduPCSUA {
		t.Fatal("baidu not routed by url")
	}
	if _, ok := FindProvider("baidu", "https://whatever.example/x"); !ok {
		t.Fatal("explicit id not honoured")
	}
	if _, ok := FindProvider("", "https://example.com/file.zip"); ok {
		t.Fatal("plain url claimed")
	}
	if _, ok := FindProvider("quark", "https://pan.baidu.com/s/abc"); ok {
		t.Fatal("unknown id claimed")
	}
}

func TestNetdiskRequestJSONIsRustCompatible(t *testing.T) {
	b, _ := NetdiskRequest{ShareURL: "https://pan.baidu.com/s/abc"}.MarshalJSON()
	if string(b) != `{"share_url":"https://pan.baidu.com/s/abc","fids":[],"sekey":null}` {
		t.Fatalf("got %s", b)
	}
}
