package pan115

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/meimingqi222/quickget/internal/core"
)

// newShareServer 构造一个模拟 115cdn.com 分享 API 的测试服务器。
// 结构：根目录(cid=0) 120 个文件分页 + 1 个子目录(cid=100)，子目录里 1 个文件。
func newShareServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/webapi/share/snap"):
			q := r.URL.Query()
			if q.Get("share_code") != "goodcode" {
				fmt.Fprint(w, `{"state":false,"error":"分享码不存在"}`)
				return
			}
			cid := q.Get("cid")
			offset, _ := strconv.Atoi(q.Get("offset"))
			limit, _ := strconv.Atoi(q.Get("limit"))
			userinfo := `"userinfo":{"user_id":"123456789"},"shareinfo":{"share_title":"测试分享","share_state":1,"receive_code":"abcd","has_receive_code":1},`
			if cid == "0" || cid == "" {
				const total = 120 // 100 文件 + 19 文件 + 1 目录
				var items []string
				for i := offset; i < total && i < offset+limit; i++ {
					if i == total-1 {
						items = append(items, `{"cid":"100","n":"子目录"}`)
					} else {
						items = append(items, fmt.Sprintf(`{"fid":"f%d","n":"file%d.bin","s":%d,"sha":"abc"}`, i, i, 1000+i))
					}
				}
				fmt.Fprintf(w, `{"state":true,"data":{%s"count":%d,"list":[%s]}}`, userinfo, total, strings.Join(items, ","))
				return
			}
			if cid == "100" {
				fmt.Fprintf(w, `{"state":true,"data":{%s"count":1,"list":[{"fid":"sub1","n":"inner.txt","s":7,"sha":"def"}]}}`, userinfo)
				return
			}
			fmt.Fprint(w, `{"state":true,"data":{"count":0,"list":[]}}`)
		case strings.HasPrefix(r.URL.Path, "/webapi/share/downurl"):
			q := r.URL.Query()
			if q.Get("user_id") != "123456789" || q.Get("share_code") != "goodcode" {
				fmt.Fprint(w, `{"state":false,"error":"参数错误"}`)
				return
			}
			fid := q.Get("file_id")
			if fid == "badfile" {
				fmt.Fprint(w, `{"state":false,"error":"文件不存在"}`)
				return
			}
			fmt.Fprintf(w, `{"state":true,"data":{"fid":"%s","fn":"%s.bin","fs":"1000","url":{"url":"https://cdnnode2.115cdn.net/tok/%s.bin?t=1"}}}`, fid, fid, fid)
		default:
			http.NotFound(w, r)
		}
	}))
}

func useTestShareBase(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := shareBase
	shareBase = srv.URL
	t.Cleanup(func() { shareBase = old })
}

func useTestWebapiBase(t *testing.T, srv *httptest.Server) {
	t.Helper()
	old := webapiBase
	webapiBase = srv.URL
	t.Cleanup(func() { webapiBase = old })
}

const testShareURL = "https://115cdn.com/s/goodcode?password=abcd"

func TestSnapPaginationAndRecursion(t *testing.T) {
	srv := newShareServer(t)
	defer srv.Close()
	useTestShareBase(t, srv)

	req := core.NetdiskRequest{ShareURL: testShareURL}
	res, err := EnumerateShare(context.Background(), req, "", BrowserUA, nil)
	if err != nil {
		t.Fatalf("EnumerateShare: %v", err)
	}
	// 顶层 120 项中 119 个文件 + 1 个子目录；子目录含 1 个文件 -> 总 120 个文件。
	if len(res.Files) != 120 {
		t.Fatalf("枚举文件数 = %d，期望 120", len(res.Files))
	}
	var foundInner bool
	for _, f := range res.Files {
		if f.RelPath == "子目录/inner.txt" {
			foundInner = true
		}
		if f.Size == 0 {
			t.Errorf("文件 %s 大小为 0", f.RelPath)
		}
	}
	if !foundInner {
		t.Error("未找到递归子目录文件 子目录/inner.txt")
	}
	if res.Extra["owner_uid"] != "123456789" {
		t.Errorf("owner_uid = %q", res.Extra["owner_uid"])
	}
	if res.TotalSize == 0 {
		t.Error("TotalSize 不应为 0")
	}
}

func TestSnapErrorPropagation(t *testing.T) {
	srv := newShareServer(t)
	defer srv.Close()
	useTestShareBase(t, srv)

	req := core.NetdiskRequest{ShareURL: "https://115cdn.com/s/badcode"}
	_, err := EnumerateShare(context.Background(), req, "", BrowserUA, nil)
	if err == nil || !strings.Contains(err.Error(), "分享码不存在") {
		t.Fatalf("应传播服务端错误，得到：%v", err)
	}
}

func TestParseSnapPageLooseTypes(t *testing.T) {
	// user_id 为数字、count 为字符串的宽松解析。
	raw := []byte(`{"state":true,"data":{"userinfo":{"user_id":12345},"shareinfo":{"share_title":"t","share_state":1,"has_receive_code":0},"count":"5","list":[{"fid":"x","n":"a","s":"42"}]}}`)
	page, err := parseSnapPage(raw)
	if err != nil {
		t.Fatal(err)
	}
	if page.OwnerUID != "12345" {
		t.Errorf("数字 user_id 解析失败：%q", page.OwnerUID)
	}
	if page.Count != 5 {
		t.Errorf("字符串 count 解析失败：%d", page.Count)
	}
	if len(page.Items) != 1 || uint64(page.Items[0].Size) != 42 {
		t.Errorf("条目解析错误：%+v", page.Items)
	}
	// 死链状态。
	dead, err := parseSnapPage([]byte(`{"state":true,"data":{"shareinfo":{"share_state":2},"count":0,"list":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if dead.ShareOK {
		t.Error("share_state!=1 应标记为失效")
	}
}

func TestResolveBatchShareMode(t *testing.T) {
	srv := newShareServer(t)
	defer srv.Close()
	useTestShareBase(t, srv)

	req := core.NetdiskRequest{ShareURL: testShareURL}
	sess, err := EnumerateShare(context.Background(), req, "", BrowserUA, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ResolveBatch(context.Background(), sess, sess.Files[:3], BrowserUA)
	if err != nil {
		t.Fatalf("ResolveBatch: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("换链结果数 = %d", len(out))
	}
	for _, f := range out {
		if !strings.HasPrefix(f.Dlink, "https://cdnnode2.115cdn.net/tok/") {
			t.Errorf("直链异常：%s", f.Dlink)
		}
		if !f.NeedsCookies {
			t.Error("直链应标记 NeedsCookies")
		}
		if f.ExpiresAt == 0 {
			t.Error("应设置过期时间")
		}
	}
}

func TestResolveBatchErrorPropagation(t *testing.T) {
	srv := newShareServer(t)
	defer srv.Close()
	useTestShareBase(t, srv)

	sess := &core.ShareEnumResult{
		Provider: "115",
		ShareURL: testShareURL,
		State: pan115State{
			ShareURL:  testShareURL,
			Mode:      "share",
			ShareCode: "goodcode",
			OwnerUID:  "123456789",
			PickCodes: map[string]string{},
		},
	}
	items := []core.ShareEnumItem{{FsID: "badfile", Name: "bad.bin", RelPath: "bad.bin"}}
	_, err := ResolveBatch(context.Background(), sess, items, BrowserUA)
	if err == nil || !strings.Contains(err.Error(), "文件不存在") {
		t.Fatalf("应传播 downurl 错误，得到：%v", err)
	}
}

// newDriveServer 模拟 webapi.115.com 个人网盘 API。
func newDriveServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/files" && !strings.HasPrefix(r.URL.Path, "/files/download"):
			cid := r.URL.Query().Get("cid")
			if cid == "0" {
				fmt.Fprint(w, `{"state":true,"count":2,"data":[{"fid":"100000000000000001","n":"sample.mp4","s":1048576,"pc":"pc0testpickcode01","sha1":"ABC"},{"cid":"555","n":"docs"}]}`)
				return
			}
			if cid == "555" {
				fmt.Fprint(w, `{"state":true,"count":1,"data":[{"fid":"777","n":"a.txt","s":5,"pc":"pc777","sha1":"DEF"}]}`)
				return
			}
			fmt.Fprint(w, `{"state":true,"count":0,"data":[]}`)
		case strings.HasPrefix(r.URL.Path, "/files/download"):
			if r.URL.Query().Get("pickcode") == "" {
				fmt.Fprint(w, `{"state":false,"error":"缺少 pickcode"}`)
				return
			}
			fmt.Fprintf(w, `{"state":true,"file_name":"sample.mp4","file_size":"1048576","file_id":"100000000000000001","file_url_302":"%s/dl302"}`, srvHost(r))
		case r.URL.Path == "/dl302":
			fmt.Fprint(w, `{"state":true,"file_url":"https://cdnnode1.115cdn.net/token/sample.mp4?t=1&u=2"}`)
		case r.URL.Path == "/user/space_detail":
			fmt.Fprint(w, `{"state":true}`)
		case strings.HasPrefix(r.URL.Path, "/user/vip_limit"):
			fmt.Fprint(w, `{"state":true,"data":{"user_limit":{"level":"2","level_name":"年费VIP"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func srvHost(r *http.Request) string {
	return "http://" + r.Host
}

func TestDriveEnumerateAndResolve(t *testing.T) {
	srv := newDriveServer(t)
	defer srv.Close()
	useTestWebapiBase(t, srv)

	req := core.NetdiskRequest{ShareURL: "https://115.com/?cid=0&offset=0&mode=wangpan"}
	cookies := "UID=1; CID=2; SEID=3"
	res, err := EnumerateShare(context.Background(), req, cookies, BrowserUA, nil)
	if err != nil {
		t.Fatalf("EnumerateShare: %v", err)
	}
	if len(res.Files) != 2 {
		t.Fatalf("枚举文件数 = %d，期望 2", len(res.Files))
	}
	var sub core.ShareEnumItem
	for _, f := range res.Files {
		if f.RelPath == "docs/a.txt" {
			sub = f
		}
	}
	if sub.FsID != "777" {
		t.Fatalf("未递归到 docs/a.txt：%+v", res.Files)
	}
	if sub.ServerPath != "pc777" {
		t.Errorf("ServerPath 应携带 pickcode，得到 %q", sub.ServerPath)
	}

	out, err := ResolveBatch(context.Background(), res, res.Files, BrowserUA)
	if err != nil {
		t.Fatalf("ResolveBatch: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("换链结果数 = %d", len(out))
	}
	if out[0].Dlink != "https://cdnnode1.115cdn.net/token/sample.mp4?t=1&u=2" {
		t.Errorf("两跳直链错误：%s", out[0].Dlink)
	}
}

func TestDriveRequiresLogin(t *testing.T) {
	srv := newDriveServer(t)
	defer srv.Close()
	useTestWebapiBase(t, srv)

	req := core.NetdiskRequest{ShareURL: "https://115.com/?cid=0"}
	_, err := ProbeShareRoot(context.Background(), req, "", BrowserUA)
	if err == nil || !strings.Contains(err.Error(), "登录") {
		t.Fatalf("无登录态应提示登录，得到：%v", err)
	}
}

func TestCheckLoginTiers(t *testing.T) {
	srv := newDriveServer(t)
	defer srv.Close()
	useTestWebapiBase(t, srv)

	info, err := CheckLogin("UID=1; CID=2; SEID=3", "")
	if err != nil {
		t.Fatal(err)
	}
	if !info.LoggedIn || info.Speed != core.SpeedFull || info.Label != "年费VIP" {
		t.Errorf("登录档位错误：%+v", info)
	}
	info2, err := CheckLogin("", "")
	if err != nil {
		t.Fatal(err)
	}
	if info2.LoggedIn {
		t.Error("无 Cookie 不应视为登录")
	}
}

func TestPrepareSessionShare(t *testing.T) {
	req := core.NetdiskRequest{ShareURL: testShareURL}
	res, err := PrepareSession(context.Background(), req, "", BrowserUA, map[string]string{"owner_uid": "123456789"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := cloneState(res)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != "share" || st.ShareCode != "goodcode" || st.OwnerUID != "123456789" || st.ReceiveCode != "abcd" {
		t.Errorf("PrepareSession 会话错误：%+v", st)
	}
}
