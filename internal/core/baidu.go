package core

// 百度网盘分享解析（ShareProvider 插件）。
//
// 协议链路：
//  1. GET /share/tplconfig?surl=<完整id>&fields=sign,timestamp&view_mode=1
//     → 新鲜的 sign + timestamp（无需登录态）；
//  2. GET /share/list?shorturl=<去掉首字符>&root=1&page=1&num=100&…
//     → share_id、uk、文件列表（fs_id/server_filename/path/size/isdir）；
//     文件夹/多文件分享再对每个目录用其完整 path 递归调 dir=<path>。
//     注意百度的不一致：tplconfig 用完整 id，share/list 的 shorturl 一律去掉首字符
//     （旧链接首字符多为 `1`，新版多文件分享可能是 `5`）；
//  3. POST /api/sharedownload?…&sign=&timestamp=，按最多 100 个叶子文件一批提交表单
//     encrypt=0&type=nolimit&product=share&timestamp=&uk=&primaryid=<share_id>&fid_list=[…]
//     （带提取码的分享再带 extra={"sekey":<BDCLND 解码>}）。
//  4. 已登录时转存到网盘 /QuickGet/tmp/<随机id>，再用 PCS
//     GET https://pcs.baidu.com/rest/2.0/pcs/file?app_id=…&method=download&path=<网盘路径>
//     + BDUSS Cookie + 安卓 UA → 302 到 *.baidupcs.com/file/…?bkt=… 真实直链。
//  5. 真实直链交给 HTTP 引擎，用安卓客户端 UA 下载，不带 Cookie。
//
// 逆向增强（可选，私有 submodule）：注册 BaiduReverse 后第 3 步改用 encrypt=1，
// 服务端返回加密 list，由私有实现在本地解密后直接获取 dlink，无需转存。
//
// 隐私与加速：sharedownload 的 d.pcs.baidu.com 直链需要网盘会话 Cookie，下载任务只带
// 精简后的百度 Cookie；转存 PCS 302 出来的 bkt 直链签名已含账号权益，不带 Cookie。
// BDUSS 不会流向非百度域。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

var baiduHost = "https://pan.baidu.com"

const (
	baiduAppID = "250528"
	// 分享列表 / sharedownload / share/transfer 的实测单批上限都是 100。
	baiduSharePageSize      = 100
	baiduShareDownloadBatch = 100
	baiduShareMaxDepth      = 64
	// baiduSaveDir 是转存目录。网页 sharedownload 现在常回密文，登录态改走这条换链。
	baiduSaveDir = "/QuickGet"
	// baiduCleanupUA 是清理转存文件时用的浏览器 UA。
	baiduCleanupUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36 Edg/151.0.0.0"
)

// baiduCookieKeep：解析只带这些 Cookie。完整页面 Cookie 里夹着统计字段，
// 偶尔会让头非法而被整段丢弃。
var baiduCookieKeep = []string{"BDUSS", "BDUSS_BFESS", "STOKEN", "BAIDUID", "BAIDUID_BFESS", "BDCLND", "PANWEB", "ndut_fmt", "pcsett"}

// BaiduReverse 是私有逆向模块的接入点：encrypt=1 请求体与加密 list 的解密。
type BaiduReverse interface {
	FormBodyEncrypted(timestamp, uk, shareID string, fids []string, sekey string) (string, error)
	ParseResponseWithDecrypt(text string) ([]ResolvedFile, error)
}

var (
	baiduReverseMu sync.RWMutex
	baiduReverse   BaiduReverse
)

// RegisterBaiduReverse 由私有模块在 init 里调用；未注册时回退到转存 + PCS download 方案。
func RegisterBaiduReverse(r BaiduReverse) {
	baiduReverseMu.Lock()
	baiduReverse = r
	baiduReverseMu.Unlock()
}

func currentBaiduReverse() BaiduReverse {
	baiduReverseMu.RLock()
	defer baiduReverseMu.RUnlock()
	return baiduReverse
}

type Baidu struct{}

func (Baidu) ID() string            { return "baidu" }
func (Baidu) DisplayName() string   { return "百度网盘" }
func (Baidu) Matches(u string) bool { return IsBaiduShareURL(u) }
func (Baidu) DownloadUA() string    { return BaiduPCSUA }
func (Baidu) MaxPartSize() uint64   { return BaiduPCSPartSize }
func (Baidu) CheckLogin(cookies, ua string) (AccountInfo, error) {
	return BaiduCheckLogin(cookies, ua)
}
func (Baidu) Resolve(req NetdiskRequest, cookies, ua string) ([]ResolvedFile, error) {
	return BaiduResolveShare(req, cookies, ua)
}

// BaiduEnc 按 application/x-www-form-urlencoded 转义：除 RFC 3986 非保留字符外全部转义。
func BaiduEnc(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// jsonText 与 serde_json::to_string 一致：不转义 < > &。
func jsonText(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

// SelectBaiduCookies 只保留解析需要的 Cookie，避免整段头因个别非法值被丢弃。
func SelectBaiduCookies(raw string) string {
	var kept []string
	for _, pair := range strings.Split(raw, ";") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		name, _, _ := strings.Cut(pair, "=")
		name = strings.TrimSpace(name)
		for _, keep := range baiduCookieKeep {
			if strings.EqualFold(keep, name) {
				kept = append(kept, pair)
				break
			}
		}
	}
	return strings.Join(kept, "; ")
}

func baiduCookieHeader(h http.Header, cookies string) http.Header {
	if h == nil {
		h = http.Header{}
	}
	cookies = strings.TrimSpace(cookies)
	if cookies == "" {
		return h
	}
	if !validHeaderValue(cookies) {
		logf("百度 Cookie 头无效，已丢弃")
		return h
	}
	h.Set("Cookie", cookies)
	return h
}

// IsBaiduShareURL 判断是否是能处理的分享链接。
func IsBaiduShareURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Hostname() != "pan.baidu.com" {
		return false
	}
	return strings.HasPrefix(u.Path, "/s/") || strings.HasPrefix(u.Path, "/share/")
}

// ParseBaiduSurls 从分享链接提取 id，返回（tplconfig 用的完整 id, share/list 用的 shorturl）。
//
// 百度分享 id 首字符是链接版本/类型前缀，share/list 的 shorturl 参数一律去掉它：
// `/s/1AbcDef` → tpl `1AbcDef`，shorturl `AbcDef`；
// 新版多文件分享 `/s/5Xyz…` → tpl `5Xyz…`，shorturl `Xyz…`。
// `/share/init?surl=AbcDef` 的旧版 surl 不带 `1`，tplconfig 需要补上。
func ParseBaiduSurls(raw string) (string, string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return "", "", fmt.Errorf("无法解析链接：%s", raw)
	}
	var segs []string
	for _, s := range strings.Split(u.Path, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	var rawID string
	isInit := false
	if len(segs) == 2 {
		switch {
		case segs[0] == "s":
			rawID = segs[1]
		case segs[0] == "share" && segs[1] == "init":
			rawID, isInit = u.Query().Get("surl"), true
		case segs[0] == "share":
			rawID = segs[1]
		}
	}
	if rawID == "" {
		return "", "", fmt.Errorf("链接里找不到分享 id：%s", raw)
	}
	// 新版分享 id 使用 URL-safe Base64 字符集，除字母数字外合法包含 `_` 和 `-`。
	valid := len(rawID) >= 6
	for _, c := range rawID {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			valid = false
		}
	}
	if !valid {
		return "", "", fmt.Errorf("分享 id 形态异常：%s", rawID)
	}
	id := rawID
	if isInit && !strings.HasPrefix(id, "1") {
		id = "1" + id
	}
	short := id
	if len(short) > 1 {
		short = short[1:]
	}
	return id, short, nil
}

// BDCLNDFromCookies 从 Cookie 头里取 BDCLND 并做百分号解码，即 sharedownload 的 extra.sekey。
func BDCLNDFromCookies(cookies string) (string, bool) {
	for _, pair := range strings.Split(cookies, ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(pair), "BDCLND="); ok {
			if decoded := percentDecodeLossy(v); decoded != "" {
				return decoded, true
			}
		}
	}
	return "", false
}

type baiduSession struct {
	client *HTTPClient
}

// decodeJSON 把数字留成 json.Number，避免 fs_id 这类大整数丢精度。
func decodeJSON(text string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(text)))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil || v == nil {
		return nil, errors.New("百度网盘返回了非 JSON 响应")
	}
	return v, nil
}

func (s baiduSession) getRaw(u, referer, cookies string) (string, error) {
	h := http.Header{
		"Referer":          {referer},
		"X-Requested-With": {"XMLHttpRequest"},
		"Accept":           {"application/json, text/plain, */*"},
	}
	resp, err := s.client.Do(Request{URL: u, Header: baiduCookieHeader(h, cookies), Timeout: 20 * time.Second})
	if err != nil {
		return "", fmt.Errorf("请求失败：%v", err)
	}
	text, err := resp.Text()
	if err != nil {
		return "", fmt.Errorf("读取响应失败：%v", err)
	}
	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("百度网盘返回 HTTP %s", resp.Status)
	}
	return text, nil
}

func (s baiduSession) getJSON(u, referer, cookies string) (map[string]any, error) {
	text, err := s.getRaw(u, referer, cookies)
	if err != nil {
		return nil, err
	}
	return decodeJSON(text)
}

func (s baiduSession) fetchHTML(u, cookies string) (string, bool) {
	h := http.Header{"Accept": {"text/html,application/xhtml+xml"}}
	resp, err := s.client.Do(Request{URL: u, Header: baiduCookieHeader(h, cookies), Timeout: 20 * time.Second})
	if err != nil {
		return "", false
	}
	text, err := resp.Text()
	if err != nil || !isSuccess(resp.StatusCode) {
		return "", false
	}
	return text, true
}

func (s baiduSession) postForm(u, referer, cookies, body string) (int, string, error) {
	h := http.Header{
		"Referer":          {referer},
		"Origin":           {baiduHost},
		"X-Requested-With": {"XMLHttpRequest"},
		"Content-Type":     {"application/x-www-form-urlencoded"},
	}
	resp, err := s.client.Do(Request{Method: http.MethodPost, URL: u, Header: baiduCookieHeader(h, cookies), Body: body, Timeout: 30 * time.Second})
	if err != nil {
		return 0, "", fmt.Errorf("请求失败：%v", err)
	}
	text, err := resp.Text()
	if err != nil {
		return 0, "", fmt.Errorf("读取响应失败：%v", err)
	}
	return resp.StatusCode, text, nil
}

func (s baiduSession) postJSON(u, referer, cookies, body string) (map[string]any, error) {
	status, text, err := s.postForm(u, referer, cookies, body)
	if err != nil {
		return nil, err
	}
	if !isSuccess(status) {
		return nil, fmt.Errorf("百度网盘返回 HTTP %d %s", status, http.StatusText(status))
	}
	v, err := decodeJSON(text)
	if err != nil {
		return nil, fmt.Errorf("百度网盘返回了非 JSON 响应：%s", TruncateHead(text, 200))
	}
	return v, nil
}

func BaiduErrnoOf(v map[string]any) (int64, error) {
	if n, ok := v["errno"].(json.Number); ok {
		if i, err := n.Int64(); err == nil {
			return i, nil
		}
	}
	return 0, errors.New("百度网盘响应缺少 errno（接口可能改版）")
}

// pwdFromURL 从分享页 URL 的 ?pwd= 提取提取码（明文）。
func pwdFromURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	if pwd := u.Query().Get("pwd"); strings.TrimSpace(pwd) != "" {
		return pwd
	}
	return ""
}

// verifySharePwd 对带提取码的分享执行 POST /share/verify。验证成功会 Set-Cookie 更新
// BDCLND（值 = randsk，URL 编码），响应里也带同值的 randsk 字段。返回原始 randsk
// 供调用方：百分号解码后作 sekey 参数，或原样写入 Cookie 的 BDCLND。
func (s baiduSession) verifySharePwd(surl, pwd, bdstoken, logid, referer, cookies string) (string, bool) {
	if strings.TrimSpace(pwd) == "" {
		return "", false
	}
	u := fmt.Sprintf("%s/share/verify?t=%d&surl=%s&channel=chunlei&web=1&app_id=%s", baiduHost, time.Now().UnixMilli(), BaiduEnc(surl), baiduAppID)
	if bdstoken != "" {
		u += "&bdstoken=" + BaiduEnc(bdstoken)
	}
	if logid != "" {
		u += "&logid=" + BaiduEnc(logid)
	}
	u += "&clienttype=0"
	status, text, err := s.postForm(u, referer, cookies, "pwd="+BaiduEnc(pwd)+"&vcode=&vcode_str=")
	switch {
	case err != nil:
		logf("百度 share/verify 请求失败：%v", err)
		return "", false
	case !isSuccess(status):
		logf("百度 share/verify HTTP %d", status)
		return "", false
	}
	logf("百度 share/verify 提交提取码成功（HTTP %d）", status)
	v, err := decodeJSON(text)
	if err != nil {
		return "", false
	}
	randsk, _ := v["randsk"].(string)
	if randsk == "" {
		return "", false
	}
	logf("百度 share/verify 获取新 randsk")
	return randsk, true
}

// fetchBdstoken 取 bdstoken（CSRF）。失败不影响主流程。
func (s baiduSession) fetchBdstoken(referer, cookies string) string {
	// 优先：分享页 HTML 的 yunData 里带 bdstoken，即使登录接口被风控也能拿到。
	if html, ok := s.fetchHTML(referer, cookies); ok {
		if token, ok := bdstokenFromHTML(html); ok {
			logf("百度 bdstoken 从分享页 yunData 提取成功")
			return token
		}
	}
	// 回退：gettemplatevariable 接口（需登录态）。
	u := baiduHost + "/api/gettemplatevariable?clienttype=0&web=1&app_id=" + baiduAppID + "&fields=%5B%22bdstoken%22%5D"
	v, err := s.getJSON(u, referer, cookies)
	if err != nil {
		return ""
	}
	for _, key := range []string{"data", "result"} {
		if m, ok := v[key].(map[string]any); ok {
			if t, ok := m["bdstoken"].(string); ok && t != "" {
				return t
			}
		}
	}
	return ""
}

func BaiduErrnoError(errno int64) error { return errors.New(BaiduErrnoMessage(errno)) }

// ParseTplconfig 解析第 1 步：新鲜的 sign + timestamp。
func ParseTplconfig(v map[string]any) (sign, ts string, err error) {
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return "", "", err
	}
	if errno != 0 {
		return "", "", BaiduErrnoError(errno)
	}
	data, ok := v["data"].(map[string]any)
	if !ok {
		return "", "", errors.New("tplconfig 缺少 data 字段")
	}
	ts, ok = JSONAsString(data["timestamp"])
	if !ok {
		return "", "", errors.New("tplconfig 缺少 timestamp")
	}
	sign, ok = JSONAsString(data["sign"])
	if !ok {
		return "", "", errors.New("tplconfig 缺少 sign")
	}
	if ts == "" || sign == "" {
		return "", "", errors.New("tplconfig 返回的 sign/timestamp 为空")
	}
	return sign, ts, nil
}

// ShareInfo 是第 2 步产物：分享元信息 + 顶层文件列表。
type ShareInfo struct {
	ShareID, UK, Title string
	Files              []ShareFile
	// CurTotal 是当前目录总条目数；share/list 只在部分响应里给，能用来并行翻页。
	CurTotal int
}

type ShareFile struct {
	FsID string
	Name string
	// Path 是分享源网盘里的绝对路径，/share/list 的 dir 参数要用它。
	Path string
	// RelPath 是相对分享根的路径（`/` 分隔），用于本地保留目录层级。
	RelPath string
	Size    uint64
	IsDir   bool
}

// JSONAsString 统一百度接口里随机出现的数字/字符串。
func JSONAsString(v any) (string, bool) {
	switch x := v.(type) {
	case json.Number:
		return x.String(), true
	case string:
		return x, true
	}
	return "", false
}

func jsonUint(v any) uint64 {
	s, ok := JSONAsString(v)
	if !ok {
		return 0
	}
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

func ParseShareList(v map[string]any) (ShareInfo, error) {
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return ShareInfo{}, err
	}
	if errno != 0 {
		return ShareInfo{}, BaiduErrnoError(errno)
	}
	shareID, ok := JSONAsString(v["share_id"])
	if !ok {
		return ShareInfo{}, errors.New("share/list 缺少 share_id")
	}
	uk, ok := JSONAsString(v["uk"])
	if !ok {
		return ShareInfo{}, errors.New("share/list 缺少 uk")
	}
	info := ShareInfo{ShareID: shareID, UK: uk, CurTotal: int(jsonUint(v["cur_total"]))}
	if t, ok := v["title"].(string); ok {
		info.Title = strings.Trim(t, "/")
	}
	list, _ := v["list"].([]any)
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fsID, ok := JSONAsString(item["fs_id"])
		if !ok {
			continue
		}
		isDir, _ := JSONAsString(item["isdir"])
		name, _ := item["server_filename"].(string)
		path, _ := item["path"].(string)
		info.Files = append(info.Files, ShareFile{FsID: fsID, Name: name, Path: path, Size: jsonUint(item["size"]), IsDir: isDir == "1"})
	}
	return info, nil
}

type shareListParams struct {
	shorturl string
	referer  string
	cookies  string
	sekey    string
	bdstoken string
	logid    string
}

func (s baiduSession) shareListPage(p shareListParams, dir string, root bool, page int) (ShareInfo, error) {
	listURL := baiduHost + "/share/list?channel=chunlei&clienttype=0&web=1&app_id=" + baiduAppID +
		"&shorturl=" + BaiduEnc(p.shorturl)
	if root {
		listURL += "&root=1"
	} else {
		listURL += "&dir=" + BaiduEnc(dir)
	}
	listURL += "&desc=1&showempty=0&order=time&view_mode=1&page=" + strconv.Itoa(page) + "&num=" + strconv.Itoa(baiduSharePageSize)
	if p.bdstoken != "" {
		listURL += "&bdstoken=" + BaiduEnc(p.bdstoken)
	}
	if p.logid != "" {
		listURL += "&logid=" + BaiduEnc(p.logid)
	}
	// 带提取码的分享：share/list 也要携带 sekey，否则返回“提取码验证失败”。
	if p.sekey != "" {
		listURL += "&sekey=" + BaiduEnc(p.sekey)
	}
	rawList, err := s.getRaw(listURL, p.referer, p.cookies)
	if err != nil {
		return ShareInfo{}, err
	}
	listV, err := decodeJSON(rawList)
	if err != nil {
		return ShareInfo{}, errors.New("share/list 返回非 JSON")
	}
	return ParseShareList(listV)
}

func (s baiduSession) shareDirAll(p shareListParams, dir string, root bool) ([]ShareFile, ShareInfo, error) {
	pageWithRetry := func(page int) (ShareInfo, error) {
		info, err := s.shareListPage(p, dir, root, page)
		// 大目录会连续翻很多页，偶发网络抖动/限流不应让整棵分享树失败。
		for attempt := 0; err != nil && attempt < 2; attempt++ {
			time.Sleep(time.Duration(attempt+1) * 400 * time.Millisecond)
			info, err = s.shareListPage(p, dir, root, page)
		}
		return info, err
	}

	first, err := pageWithRetry(1)
	if err != nil {
		return nil, ShareInfo{}, err
	}
	all := append([]ShareFile(nil), first.Files...)
	if first.CurTotal > len(first.Files) {
		totalPages := (first.CurTotal + baiduSharePageSize - 1) / baiduSharePageSize
		if totalPages > 10000 {
			return nil, ShareInfo{}, errors.New("分享文件分页过多，已中止遍历")
		}
		type pageResult struct {
			files []ShareFile
			err   error
		}
		results := make([]pageResult, totalPages+1)
		jobs := make(chan int)
		workers := min(4, totalPages-1)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for page := range jobs {
					info, err := pageWithRetry(page)
					results[page] = pageResult{files: info.Files, err: err}
				}
			}()
		}
		for page := 2; page <= totalPages; page++ {
			jobs <- page
		}
		close(jobs)
		wg.Wait()
		for page := 2; page <= totalPages; page++ {
			if results[page].err != nil {
				return nil, ShareInfo{}, results[page].err
			}
			all = append(all, results[page].files...)
		}
		return all, first, nil
	}
	if first.CurTotal > 0 || len(first.Files) < baiduSharePageSize {
		return all, first, nil
	}

	// 老响应没有 cur_total 时退回顺序翻页，用短页判断结束。
	for page := 2; ; page++ {
		info, err := pageWithRetry(page)
		if err != nil {
			return nil, ShareInfo{}, err
		}
		all = append(all, info.Files...)
		if len(info.Files) < baiduSharePageSize {
			return all, first, nil
		}
		if page >= 10000 {
			return nil, ShareInfo{}, errors.New("分享文件分页过多，已中止遍历")
		}
	}
}

func sharePathJoin(parent, name string) string {
	if parent == "" || parent == "/" {
		return "/" + name
	}
	return strings.TrimRight(parent, "/") + "/" + name
}

func shareRelJoin(parent, name string) string {
	if parent == "" {
		return name
	}
	return parent + "/" + name
}

// listShareRecursive 按官方客户端的行为展开多文件/文件夹分享：根目录分页列出，
// 对每个目录再用其完整 path 递归调 /share/list?dir=…。RelPath 保留分享内层级。
func (s baiduSession) listShareRecursive(p shareListParams) (ShareInfo, []ShareFile, error) {
	rootFiles, info, err := s.shareDirAll(p, "/", true)
	if err != nil {
		return ShareInfo{}, nil, err
	}
	type pendingDir struct {
		file  ShareFile
		depth int
	}
	var out []ShareFile
	var queue []pendingDir
	push := func(f ShareFile, parentPath, parentRel string, depth int) {
		if f.Name == "" && f.Path != "" {
			f.Name = f.Path[strings.LastIndexByte(f.Path, '/')+1:]
		}
		if f.Path == "" {
			f.Path = sharePathJoin(parentPath, f.Name)
		}
		f.RelPath = shareRelJoin(parentRel, f.Name)
		out = append(out, f)
		if f.IsDir {
			queue = append(queue, pendingDir{file: f, depth: depth})
		}
	}
	for _, f := range rootFiles {
		push(f, "", "", 0)
	}
	seenDirs := map[string]bool{}
	for len(queue) > 0 {
		d := queue[0]
		queue = queue[1:]
		key := d.file.FsID
		if key == "" {
			key = d.file.Path
		}
		if seenDirs[key] {
			continue
		}
		seenDirs[key] = true
		if d.depth+1 > baiduShareMaxDepth {
			return ShareInfo{}, nil, fmt.Errorf("分享目录层级超过 %d 层，已中止遍历", baiduShareMaxDepth)
		}
		children, _, err := s.shareDirAll(p, d.file.Path, false)
		if err != nil {
			return ShareInfo{}, nil, fmt.Errorf("展开目录 %s：%v", d.file.RelPath, err)
		}
		for _, child := range children {
			push(child, d.file.Path, d.file.RelPath, d.depth+1)
		}
	}
	return info, out, nil
}

func selectShareFiles(entries []ShareFile, requested []string) []ShareFile {
	requested = compactStrings(requested)
	if len(requested) == 0 {
		var files []ShareFile
		for _, f := range entries {
			if !f.IsDir {
				files = append(files, f)
			}
		}
		return files
	}
	want := make(map[string]bool, len(requested))
	for _, id := range requested {
		want[id] = true
	}
	dirsByID := make(map[string]ShareFile)
	seen := make(map[string]bool)
	for _, f := range entries {
		if f.IsDir {
			dirsByID[f.FsID] = f
		}
	}
	var files []ShareFile
	inSelectedDir := func(f ShareFile) bool {
		for id, d := range dirsByID {
			if !want[id] {
				continue
			}
			if f.RelPath == d.RelPath || strings.HasPrefix(f.RelPath, d.RelPath+"/") {
				return true
			}
		}
		return false
	}
	for _, f := range entries {
		if f.IsDir {
			if want[f.FsID] {
				seen[f.FsID] = true
			}
			continue
		}
		if want[f.FsID] || inSelectedDir(f) {
			files = append(files, f)
			seen[f.FsID] = true
		}
	}
	// 兼容旧调用方直接传叶子 fid：即使分享树遍历漏掉，也按原语义请求这个 id。
	for _, id := range requested {
		if !seen[id] {
			files = append(files, ShareFile{FsID: id})
		}
	}
	return files
}

func compactStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func shareFileMap(files []ShareFile) map[string]ShareFile {
	out := make(map[string]ShareFile, len(files))
	for _, f := range files {
		out[f.FsID] = f
	}
	return out
}

func applyShareFileMetadata(files []ResolvedFile, entries []ShareFile) {
	meta := shareFileMap(entries)
	for i := range files {
		m, ok := meta[files[i].FsID]
		if !ok {
			continue
		}
		if files[i].Filename == "" {
			files[i].Filename = m.Name
		}
		if files[i].Size == 0 {
			files[i].Size = m.Size
		}
		if rel := SanitizeRelativePath(m.RelPath); rel != "" {
			files[i].RelativePath = rel
		}
	}
}

// BaiduRequestQuery 是第 3 步 sharedownload 的查询串。sign/timestamp 必须成对，来自 tplconfig。
func BaiduRequestQuery(sign, timestamp string) string {
	return baiduRequestQueryFull(sign, timestamp, "", "", "")
}

func baiduRequestQueryFull(sign, timestamp, bdstoken, logid, jsToken string) string {
	q := fmt.Sprintf("app_id=%s&channel=chunlei&clienttype=0&web=1&sign=%s&timestamp=%s", baiduAppID, BaiduEnc(sign), BaiduEnc(timestamp))
	for _, kv := range [][2]string{{"bdstoken", bdstoken}, {"logid", logid}, {"jsToken", jsToken}} {
		if v := strings.TrimSpace(kv[1]); v != "" {
			q += "&" + kv[0] + "=" + BaiduEnc(v)
		}
	}
	return q
}

// LogidFromCookies：页面 boot 脚本把 BAIDUID 做标准 Base64 当作 logid。
func LogidFromCookies(cookies string) (string, bool) {
	v, ok := cookieNamed(cookies, "BAIDUID")
	if !ok {
		return "", false
	}
	return base64.StdEncoding.EncodeToString([]byte(v)), true
}

func cookieNamed(cookies, name string) (string, bool) {
	for _, pair := range strings.Split(cookies, ";") {
		n, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && strings.EqualFold(strings.TrimSpace(n), name) {
			if v = strings.TrimSpace(v); v != "" {
				return v, true
			}
		}
	}
	return "", false
}

// ExtractJSToken 从分享页 HTML（或 URL 编码后的内联脚本）抠 jsToken。
func ExtractJSToken(html string) (string, bool) {
	for _, marker := range []string{`fn("`, "fn(%22", "fn%28%22"} {
		i := strings.Index(html, marker)
		if i < 0 {
			continue
		}
		rest := html[i+len(marker):]
		end := 0
		for end < len(rest) && isHex(rest[end]) {
			end++
		}
		if end >= 32 {
			return rest[:end], true
		}
	}
	return "", false
}

// setBDCLNDInCookie 把 Cookie 串里的 BDCLND 替换为新值（URL 编码，与 verify 的 Set-Cookie 一致）。
func setBDCLNDInCookie(cookies, value string) string {
	var parts []string
	replaced := false
	for _, pair := range strings.Split(cookies, ";") {
		p := strings.TrimSpace(pair)
		switch {
		case strings.HasPrefix(p, "BDCLND=") && !replaced:
			parts = append(parts, "BDCLND="+value)
			replaced = true
		case p != "":
			parts = append(parts, p)
		}
	}
	if !replaced && value != "" {
		parts = append(parts, "BDCLND="+value)
	}
	return strings.Join(parts, "; ")
}

// bdstokenFromHTML 从分享页 HTML 的 yunData 里提取 bdstoken（每个分享页动态生成）。
func bdstokenFromHTML(html string) (string, bool) {
	for _, marker := range []string{"bdstoken: '", "bdstoken:'", `"bdstoken":"`, `"bdstoken": "`} {
		i := strings.Index(html, marker)
		if i < 0 {
			continue
		}
		rest := html[i+len(marker):]
		end := 0
		for end < len(rest) {
			c := rest[end]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
				break
			}
			end++
		}
		if end >= 16 {
			return rest[:end], true
		}
	}
	return "", false
}

// BaiduFormBody 构造 encrypt=0 的 sharedownload 请求体，请求明文 list。
func BaiduFormBody(timestamp, uk, shareID string, fids []string, sekey string) (string, error) {
	return BaiduShareDownloadBody("0", timestamp, uk, shareID, fids, sekey)
}

// BaiduShareDownloadBody 按 encrypt 标志构造 sharedownload 请求体；私有逆向模块用 "1"。
func BaiduShareDownloadBody(encrypt, timestamp, uk, shareID string, fids []string, sekey string) (string, error) {
	ids := make([]string, 0, len(fids))
	for _, raw := range fids {
		id, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
		if err != nil {
			return "", fmt.Errorf("无效的文件 id：%s", raw)
		}
		ids = append(ids, strconv.FormatUint(id, 10))
	}
	if len(ids) == 0 {
		return "", errors.New("没有可下载的文件")
	}
	body := fmt.Sprintf("encrypt=%s&type=nolimit&product=share&timestamp=%s&uk=%s&primaryid=%s&fid_list=%%5B%s%%5D",
		encrypt, BaiduEnc(timestamp), BaiduEnc(uk), BaiduEnc(shareID), strings.Join(ids, ","))
	if sekey = strings.TrimSpace(sekey); sekey != "" {
		body += "&extra=" + BaiduEnc(jsonText(map[string]string{"sekey": sekey}))
	}
	return body, nil
}

// BaiduParseResponse 解析第 3 步响应：明文 dlink 列表。加密 list 交给已注册的逆向模块。
func BaiduParseResponse(text string) ([]ResolvedFile, error) {
	v, err := decodeJSON(text)
	if err != nil {
		return nil, err
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		logf("百度 sharedownload errno=%d：%s", errno, TruncateHead(text, 400))
		return nil, BaiduErrnoError(errno)
	}
	if s, ok := v["list"].(string); ok && s != "" {
		if r := currentBaiduReverse(); r != nil {
			return r.ParseResponseWithDecrypt(text)
		}
		logf("百度 sharedownload 返回加密 list（长度 %d），未启用逆向模块", len(s))
		return nil, errors.New("服务端返回了加密直链列表。请启用 baidureverse 构建后重试；若持续出现，请在浏览器里打开该分享页确认可正常下载")
	}
	list, ok := v["list"].([]any)
	if !ok {
		logf("百度 sharedownload 缺少 list 字段：%s", TruncateHead(text, 400))
		return nil, errors.New("百度网盘响应缺少 list 字段（接口可能改版）")
	}
	return BaiduParseDlinkItems(list)
}

// baiduCredentialURL 只允许把百度会话 Cookie 发到 baidu.com 及其子域。
// 服务端异常/被篡改时返回的外域 dlink 不应拿到 BDUSS。
func baiduCredentialURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "baidu.com" || strings.HasSuffix(host, ".baidu.com")
}

// BaiduParseDlinkItems 从 dlink item 数组提取 ResolvedFile 列表。
func BaiduParseDlinkItems(list []any) ([]ResolvedFile, error) {
	var out []ResolvedFile
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		dlink, _ := item["dlink"].(string)
		if dlink == "" {
			continue
		}
		// 个别入口会把 & 转义成 HTML 实体，顺手修掉。
		dlink = strings.ReplaceAll(dlink, "&amp;", "&")
		name, _ := item["server_filename"].(string)
		if name == "" {
			name = BaiduFallbackName(dlink)
		}
		fsid, _ := JSONAsString(item["fs_id"])
		out = append(out, ResolvedFile{Dlink: dlink, Filename: name, Size: jsonUint(item["size"]), FsID: fsid, NeedsCookies: baiduCredentialURL(dlink)})
	}
	if len(out) == 0 {
		return nil, errors.New("sharedownload 响应中没有可下载的文件")
	}
	return out, nil
}

func TruncateHead(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func BaiduFallbackName(dlink string) string {
	path := beforeQuery(dlink)
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:]
	}
	return percentDecodeLossy(path)
}

type transferred struct {
	fromFsID, toFsID, toPath string
}

func jsonArrays(v map[string]any, keys ...string) [][]any {
	var out [][]any
	for _, k := range keys {
		var raw any
		if k == "extra.list" {
			if extra, ok := v["extra"].(map[string]any); ok {
				raw = extra["list"]
			}
		} else {
			raw = v[k]
		}
		if arr, ok := raw.([]any); ok {
			out = append(out, arr)
		}
	}
	return out
}

// parseTransferDest 解析转存响应：extra.list / info / list 三种形态都见过。
func parseTransferDest(v map[string]any) ([]transferred, error) {
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		return nil, BaiduErrnoError(errno)
	}
	var out []transferred
	for _, arr := range jsonArrays(v, "extra.list", "info", "list") {
		for _, raw := range arr {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			// info[] 里常见的是分享侧 fsid/path，不能拿去换自己网盘的直链。
			toFs, _ := JSONAsString(item["to_fs_id"])
			toPath, _ := item["to"].(string)
			if toFs == "" && toPath == "" {
				continue
			}
			from, _ := JSONAsString(item["from_fs_id"])
			out = append(out, transferred{fromFsID: from, toFsID: toFs, toPath: toPath})
		}
		if len(out) > 0 {
			break
		}
	}
	if len(out) == 0 {
		return nil, errors.New("转存成功但响应里没有文件 id")
	}
	return out, nil
}

// parseOwnDlinks 解析自己网盘的 filemetas / download 响应。
func parseOwnDlinks(v map[string]any) ([]ResolvedFile, error) {
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		return nil, BaiduErrnoError(errno)
	}
	var out []ResolvedFile
	for _, arr := range jsonArrays(v, "info", "dlink", "list") {
		for _, raw := range arr {
			item, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			dlink, _ := item["dlink"].(string)
			if dlink == "" {
				continue
			}
			dlink = strings.ReplaceAll(dlink, "&amp;", "&")
			name, _ := item["server_filename"].(string)
			if name == "" {
				name, _ = item["filename"].(string)
			}
			if name == "" {
				if p, ok := item["path"].(string); ok {
					name = p[strings.LastIndexByte(p, '/')+1:]
				}
			}
			if name == "" {
				name = BaiduFallbackName(dlink)
			}
			fsid, _ := JSONAsString(item["fs_id"])
			out = append(out, ResolvedFile{Dlink: dlink, Filename: name, Size: jsonUint(item["size"]), FsID: fsid})
		}
		if len(out) > 0 {
			break
		}
	}
	return out, nil
}

func queryWithToken(base, bdstoken string) string {
	if t := strings.TrimSpace(bdstoken); t != "" {
		return base + "&bdstoken=" + BaiduEnc(t)
	}
	return base
}

// ensureSaveDir 在网盘创建目录（已存在则视为成功）。path 须是绝对路径。
func (s baiduSession) ensureSaveDir(referer, cookies, bdstoken, path string) error {
	u := queryWithToken(baiduHost+"/api/create?a=commit&channel=chunlei&clienttype=0&web=1&app_id="+baiduAppID, bdstoken)
	v, err := s.postJSON(u, referer, cookies, "path="+BaiduEnc(path)+"&isdir=1&block_list=%5B%5D")
	if err != nil {
		return err
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		errno = -1
	}
	// 0 成功；-8 / 31061 目录已在。
	if errno == 0 || errno == -8 || errno == 31061 {
		return nil
	}
	return BaiduErrnoError(errno)
}

// shortID 生成 8 字符短 id，用于转存临时子目录名。
func shortID() string {
	return fmt.Sprintf("%08x", uint64(time.Now().UnixNano())&0xFFFFFFFF)
}

func (s baiduSession) transferShareBatch(referer, cookies, bdstoken, uk, shareID string, fids []string, sekey, tmpDir string) ([]transferred, error) {
	body := fmt.Sprintf("fsidlist=%%5B%s%%5D&path=%s", strings.Join(fids, ","), BaiduEnc(tmpDir))
	lastErr := errors.New("转存失败")
	for _, async := range []string{"0", "1"} {
		q := fmt.Sprintf("shareid=%s&from=%s&ondup=newcopy&async=%s&channel=chunlei&clienttype=0&web=1&app_id=%s", BaiduEnc(shareID), BaiduEnc(uk), async, baiduAppID)
		if t := strings.TrimSpace(bdstoken); t != "" {
			q += "&bdstoken=" + BaiduEnc(t)
		}
		if sk := strings.TrimSpace(sekey); sk != "" {
			q += "&sekey=" + BaiduEnc(sk)
		}
		v, err := s.postJSON(baiduHost+"/share/transfer?"+q, referer, cookies, body)
		if err != nil {
			lastErr = err
			continue
		}
		logf("百度转存 async=%s：%s", async, TruncateHead(jsonText(v), 400))
		if d, err := parseTransferDest(v); err == nil {
			return d, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

func (s baiduSession) dlinkViaTransfer(referer, cookies, bdstoken, uk, shareID string, wanted []ShareFile, sekey string) ([]ResolvedFile, error) {
	if err := s.ensureSaveDir(referer, cookies, bdstoken, baiduSaveDir); err != nil {
		return nil, err
	}
	tmpParent := baiduSaveDir + "/tmp"
	if err := s.ensureSaveDir(referer, cookies, bdstoken, tmpParent); err != nil {
		return nil, err
	}
	// 每次转存用唯一子目录，避免同名文件冲突，也便于下载后清理。百度网盘不允许以点号
	// 开头的目录名（如 .tmp），否则会自动退化在根目录创建 QuickGet_日期 文件夹。
	tmpDir := tmpParent + "/" + shortID()
	if err := s.ensureSaveDir(referer, cookies, bdstoken, tmpDir); err != nil {
		return nil, err
	}
	// 后续任何一步失败都不会创建下载任务；即使接口报错也可能有部分文件已转存，
	// 所以除了成功返回下载链接外，都要清掉整个本次临时目录。
	keepCopies := false
	defer func() {
		if !keepCopies {
			if err := BaiduDeleteFiles(cookies, []string{tmpDir}); err != nil {
				logf("百度转存失败后的临时目录清理失败：%v", err)
			}
		}
	}()
	metaByID := shareFileMap(wanted)
	var fids []string
	for _, f := range wanted {
		if strings.TrimSpace(f.FsID) != "" {
			fids = append(fids, f.FsID)
		}
	}
	if len(fids) == 0 {
		return nil, errors.New("没有可转存的文件")
	}
	var dest []transferred
	for start := 0; start < len(fids); start += baiduShareDownloadBatch {
		end := min(start+baiduShareDownloadBatch, len(fids))
		d, err := s.transferShareBatch(referer, cookies, bdstoken, uk, shareID, fids[start:end], sekey, tmpDir)
		if err != nil {
			return nil, err
		}
		dest = append(dest, d...)
	}

	var paths, fsids []string
	var items []pcsItem
	ownToShareFsID := make(map[string]string, len(dest))
	for _, d := range dest {
		if d.toPath != "" {
			paths = append(paths, d.toPath)
			// 用分享侧 from_fs_id 查回大小与原始相对路径（转存响应本身不带 size）。
			meta := metaByID[d.fromFsID]
			items = append(items, pcsItem{path: d.toPath, size: meta.Size, fsID: d.fromFsID, relPath: meta.RelPath})
		}
		if d.toFsID != "" {
			fsids = append(fsids, d.toFsID)
			ownToShareFsID[d.toFsID] = d.fromFsID
		}
	}
	// 优先走 PCS download：BDUSS + 安卓 UA → 302 真实直链（*.baidupcs.com?bkt=…）。
	// 网页通道 filemetas 拿到的 dlink 下载时 CDN 回 31362 sign error（缺 access_token
	// 身份），只有 PCS file?method=download 用 BDUSS 走 302 出来的 bkt 直链能下。
	if len(items) > 0 {
		files, err := pcsDownloadLink(cookies, items)
		switch {
		case err != nil:
			logf("百度 PCS download 失败：%v，回退 filemetas", err)
		case len(files) > 0:
			restoreShareFsIDs(files, ownToShareFsID)
			applyShareFileMetadata(files, wanted)
			keepCopies = true
			return files, nil
		default:
			logf("百度 PCS download 返回空，回退 filemetas")
		}
	}

	// 回退：网页通道 filemetas 换 dlink（可能 sign error，但保留作兜底）。
	metaURL := queryWithToken(baiduHost+"/api/filemetas?dlink=1&channel=chunlei&clienttype=0&web=1&app_id="+baiduAppID, bdstoken)
	var metaBody string
	switch {
	case len(fsids) > 0:
		metaBody = "fsids=%5B" + strings.Join(fsids, ",") + "%5D"
	case len(paths) > 0:
		metaBody = "target=" + BaiduEnc(jsonText(paths))
	default:
		return nil, errors.New("转存响应缺少目标文件")
	}
	meta, err := s.postJSON(metaURL, referer, cookies, metaBody)
	if err != nil {
		return nil, err
	}
	logf("百度 filemetas：%s", TruncateHead(jsonText(meta), 400))
	files, err := parseOwnDlinks(meta)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 && len(fsids) > 0 {
		// filemetas 没给 dlink 时再试一次自己网盘的 download 接口。
		dlURL := queryWithToken(baiduHost+"/api/download?channel=chunlei&clienttype=0&web=1&app_id="+baiduAppID, bdstoken)
		dl, err := s.postJSON(dlURL, referer, cookies, "fidlist=%5B"+strings.Join(fsids, ",")+"%5D&type=dlink")
		if err != nil {
			return nil, err
		}
		files, err = parseOwnDlinks(dl)
		if err != nil {
			return nil, err
		}
	}
	if len(files) == 0 {
		return nil, errors.New("转存成功但没拿到直链")
	}
	restoreShareFsIDs(files, ownToShareFsID)
	applyShareFileMetadata(files, wanted)
	keepCopies = true
	return files, nil
}

func restoreShareFsIDs(files []ResolvedFile, ownToShare map[string]string) {
	for i := range files {
		if shareFsID, ok := ownToShare[files[i].FsID]; ok && shareFsID != "" {
			files[i].FsID = shareFsID
		}
	}
}

type pcsItem struct {
	path    string
	size    uint64
	fsID    string
	relPath string
}

// pcsDownloadLink 用 PCS file?method=download 换真实直链。
//
// 用 BDUSS Cookie + 安卓客户端 UA 请求，服务端回 302，Location 即
// *.baidupcs.com/file/…?bkt=… 真实直链。该直链只需安卓 UA 即可下载，不带 Cookie
// （bkt 签名已含身份）。这是 BaiduPCS-Go 的下载方式，无需 OAuth access_token。
func pcsDownloadLink(cookies string, items []pcsItem) ([]ResolvedFile, error) {
	client, err := newHTTPClient(BaiduPCSUA, "", false)
	if err != nil {
		return nil, fmt.Errorf("构建 PCS client 失败：%v", err)
	}
	var out []ResolvedFile
	for _, it := range items {
		u := "https://pcs.baidu.com/rest/2.0/pcs/file?app_id=" + baiduAppID + "&method=download&path=" + BaiduEnc(it.path)
		resp, err := client.Do(Request{URL: u, Header: attachAuth(nil, "", cookies), Timeout: 30 * time.Second})
		if err != nil {
			return nil, fmt.Errorf("PCS download 请求失败：%v", err)
		}
		if resp.StatusCode != http.StatusFound {
			body, _ := resp.Text()
			return nil, fmt.Errorf("PCS download 返回 %s：%s", resp.Status, TruncateHead(body, 200))
		}
		loc := resp.Header.Get("Location")
		resp.Close()
		if loc == "" {
			return nil, errors.New("PCS download 返回 302 但缺 Location")
		}
		logf("百度 PCS download 302：%s", TruncateHead(loc, 160))
		name := it.path[strings.LastIndexByte(it.path, '/')+1:]
		if name != "" {
			name = percentDecodeLossy(name)
		} else {
			name = BaiduFallbackName(loc)
		}
		out = append(out, ResolvedFile{
			Dlink:        loc,
			Filename:     name,
			Size:         it.size,
			FsID:         it.fsID,
			RelativePath: SanitizeRelativePath(it.relPath),
			TransferPath: it.path,
		})
	}
	return out, nil
}

// BaiduDeleteFiles 删除网盘里的文件/目录，用于下载完成后清理转存的临时文件。
// 失败会返回错误，让调用方保留任务里的清理信息并在下次启动时重试。
func BaiduDeleteFiles(cookies string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	trimmed := SelectBaiduCookies(cookies)
	client, err := NewHTTPClient(baiduCleanupUA, "")
	if err != nil {
		logf("百度清理：构建 client 失败：%v", err)
		return fmt.Errorf("构建 client 失败：%v", err)
	}
	s := baiduSession{client}
	bdstoken := s.fetchBdstoken(baiduHost, trimmed)
	u := queryWithToken(baiduHost+"/api/filemanager?opera=delete&async=0&onnest=fail&channel=chunlei&clienttype=0&web=1&app_id="+baiduAppID, bdstoken)
	v, err := s.postJSON(u, baiduHost, trimmed, "filelist="+BaiduEnc(jsonText(paths)))
	if err != nil {
		logf("百度清理失败：%v", err)
		return err
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return err
	}
	logf("百度清理 %d 个文件：errno=%d", len(paths), errno)
	if errno != 0 {
		return BaiduErrnoError(errno)
	}
	return nil
}

// BaiduErrnoMessage 给常见 errno 可读解释；没收录的原样带出数字。
func BaiduErrnoMessage(errno int64) string {
	switch errno {
	case -62:
		return "触发风控：请在浏览器里刷新该分享页完成验证后重试"
	case -9:
		return "文件不存在或已被移除"
	case -12:
		return "该分享已被取消或删除"
	case -6:
		return "身份验证失败：Cookie 已失效，请重新登录百度账号"
	case -20:
		return "今日下载流量已达上限（账号限速额度用完）"
	case -33:
		return "该分享需要提取码，请先在浏览器里打开并输入提取码"
	case -70:
		return "分享者账号异常，分享不可用"
	case 105:
		return "分享链接无效"
	case 2:
		return "参数被拒绝：sign 可能已过期，请稍后重试"
	case 12, 31061:
		return "网盘里已有同名文件"
	case -7, -30:
		return "转存路径无效"
	case 130:
		return "网盘容量不足，转存失败"
	case 9019:
		return "账号验证失败(9019 need verify)：服务端不接受当前登录态。\n请确认浏览器已登录 pan.baidu.com，重载 QuickGet 扩展后再试"
	case 9013:
		return "账号受限(9013)：该账号下载功能被临时封禁，请更换账号或等待解封"
	case 8001:
		return "账号受限(8001)：同 9019，请更换账号或重新获取完整 Cookie"
	}
	return fmt.Sprintf("百度网盘返回错误码 %d", errno)
}

// HasBDUSS 只看 Cookie 判断是否可能已登录（不发请求）。
func HasBDUSS(cookies string) bool {
	for _, pair := range strings.Split(cookies, ";") {
		name, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && strings.TrimSpace(name) == "BDUSS" && len(strings.TrimSpace(value)) > 32 {
			return true
		}
	}
	return false
}

// ParseMembership 解析 membership/user 响应。error_code != 0 一律视为未登录（含 Cookie 过期）。
func ParseMembership(v map[string]any) AccountInfo {
	if n, ok := v["error_code"].(json.Number); !ok || n.String() != "0" {
		return AccountInfo{Speed: SpeedThrottled}
	}
	// detail_cluster: "svip" / "vip" / 空；免费账号 current_product 可能为 null。
	var cluster string
	if p, ok := v["current_product"].(map[string]any); ok {
		cluster, _ = p["detail_cluster"].(string)
	}
	switch cluster {
	case "svip", "svip10":
		return AccountInfo{LoggedIn: true, Speed: SpeedFull, Label: "SVIP"}
	case "vip":
		return AccountInfo{LoggedIn: true, Speed: SpeedBoosted, Label: "会员"}
	}
	return AccountInfo{LoggedIn: true, Speed: SpeedThrottled}
}

// BaiduCheckLogin 探测当前登录身份。网络失败不致命：调用方按 Unknown 继续解析。
func BaiduCheckLogin(cookies, ua string) (AccountInfo, error) {
	cookies = SelectBaiduCookies(cookies)
	if !HasBDUSS(cookies) {
		return AccountInfo{Speed: SpeedThrottled}, nil
	}
	client, err := NewHTTPClient(ua, "")
	if err != nil {
		return AccountInfo{}, err
	}
	h := http.Header{"Referer": {baiduHost + "/"}, "X-Requested-With": {"XMLHttpRequest"}}
	resp, err := client.Do(Request{
		Method:  http.MethodPost,
		URL:     baiduHost + "/rest/2.0/membership/user?channel=chunlei&clienttype=0&web=1&app_id=" + baiduAppID,
		Header:  baiduCookieHeader(h, cookies),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return AccountInfo{}, fmt.Errorf("请求失败：%v", err)
	}
	text, err := resp.Text()
	if err != nil {
		return AccountInfo{}, fmt.Errorf("读取响应失败：%v", err)
	}
	if !isSuccess(resp.StatusCode) {
		return AccountInfo{}, fmt.Errorf("百度网盘返回 HTTP %s", resp.Status)
	}
	v, err := decodeJSON(text)
	if err != nil {
		return AccountInfo{}, err
	}
	return ParseMembership(v), nil
}

// BaiduResolveShare 完整解析：分享链接 + 浏览器 Cookie → 明文 dlink 列表。
// 共 2~4 个小 API 调用，阻塞 IO，放到后台 goroutine 执行。
func BaiduResolveShare(req NetdiskRequest, rawCookies, ua string) ([]ResolvedFile, error) {
	if !IsBaiduShareURL(req.ShareURL) {
		return nil, fmt.Errorf("不是百度网盘分享链接：%s", req.ShareURL)
	}
	tplSurl, listSurl, err := ParseBaiduSurls(req.ShareURL)
	if err != nil {
		return nil, err
	}
	client, err := NewHTTPClient(ua, "")
	if err != nil {
		return nil, err
	}
	s := baiduSession{client}
	cookies := SelectBaiduCookies(rawCookies)
	jsToken := strings.TrimSpace(req.JSToken)
	if len(jsToken) < 32 {
		jsToken = ""
		if html, ok := s.fetchHTML(req.ShareURL, cookies); ok {
			jsToken, _ = ExtractJSToken(html)
		}
	}
	logid, _ := LogidFromCookies(cookies)
	_, hasBDCLND := BDCLNDFromCookies(cookies)
	logf("百度解析：BDUSS=%t BDCLND=%t jsToken=%t logid=%t cookie_bytes=%d ua=%s",
		HasBDUSS(cookies), hasBDCLND, jsToken != "", logid != "", len(cookies), ua)

	// 1. bdstoken（CSRF，从分享页 HTML 提取）。
	bdstoken := s.fetchBdstoken(req.ShareURL, cookies)

	// sekey：优先用调用方给的，否则从 Cookie 的 BDCLND 提取（带提取码的分享必需）。
	var sekey string
	if req.Sekey != nil {
		sekey = *req.Sekey
	} else {
		sekey, _ = BDCLNDFromCookies(cookies)
	}

	// 2. 带提取码的分享：先 POST /share/verify 提交明文提取码。验证成功会更新 BDCLND
	//    （= randsk），后续 tplconfig/share/list/sharedownload 都需要这份新凭证。必须在
	//    tplconfig 之前执行，否则对新分享 tplconfig 返回 9019 need verify。
	pwd := pwdFromURL(req.ShareURL)
	if pwd == "" && req.Sekey != nil {
		pwd = strings.TrimSpace(*req.Sekey)
	}
	if pwd != "" {
		if randsk, ok := s.verifySharePwd(listSurl, pwd, bdstoken, logid, req.ShareURL, cookies); ok {
			// Cookie 里的 BDCLND 保持 URL 编码；sekey 参数用解码后的原始 base64。
			cookies = setBDCLNDInCookie(cookies, randsk)
			if decoded := percentDecodeLossy(randsk); decoded != "" {
				sekey = decoded
			}
		}
	}

	// 4. 分享信息 + 递归文件列表。官方客户端对多文件/文件夹分享也是先展开目录，
	//    再按叶子文件批量换直链；dir 参数必须用列表项里的完整 path。
	info, entries, err := s.listShareRecursive(shareListParams{
		shorturl: listSurl, referer: req.ShareURL, cookies: cookies,
		sekey: sekey, bdstoken: bdstoken, logid: logid,
	})
	if err != nil {
		return nil, fmt.Errorf("share/list：%v", err)
	}
	logf("百度分享遍历完成：%d 个条目", len(entries))

	// 选定要下的文件：显式 fids 可选中文件或目录；空 = 全部叶子文件。
	wantedFiles := selectShareFiles(entries, req.Fids)
	if len(wantedFiles) == 0 {
		return nil, errors.New("分享里没有可下载的文件")
	}
	var wanted []string
	seenWanted := make(map[string]bool, len(wantedFiles))
	for _, f := range wantedFiles {
		if f.FsID != "" && !seenWanted[f.FsID] {
			seenWanted[f.FsID] = true
			wanted = append(wanted, f.FsID)
		}
	}
	if len(wanted) == 0 {
		return nil, errors.New("分享里没有可下载的文件")
	}

	// 目录可能很大，sign/timestamp 在展开完成后再取，避免递归枚举期间过期。
	fetchShareSign := func() (string, string, error) {
		tplURL := baiduHost + "/share/tplconfig?surl=" + tplSurl + "&fields=sign,timestamp&view_mode=1&channel=chunlei&clienttype=0&web=1&app_id=" + baiduAppID
		if bdstoken != "" {
			tplURL += "&bdstoken=" + BaiduEnc(bdstoken)
		}
		if logid != "" {
			tplURL += "&logid=" + BaiduEnc(logid)
		}
		tpl, err := s.getJSON(tplURL, req.ShareURL, cookies)
		if err != nil {
			return "", "", err
		}
		sign, timestamp, err := ParseTplconfig(tpl)
		if err != nil {
			return "", "", fmt.Errorf("tplconfig：%v", err)
		}
		return sign, timestamp, nil
	}
	sign, timestamp, err := fetchShareSign()
	if err != nil {
		return nil, err
	}
	signAt := time.Now()

	// 5. 换直链。注册了逆向模块时用 encrypt=1 + 本地解密，直链可直接下载，无需转存；
	//    否则 encrypt=0 请求明文 list，服务端仍回密文时转存回退。多文件按 100 个一批，
	//    响应顺序不保证与请求一致，因此用 fs_id 对回目录层级。
	var resolved []ResolvedFile
	sharedownloadOK := true
	for start := 0; start < len(wanted); start += baiduShareDownloadBatch {
		end := min(start+baiduShareDownloadBatch, len(wanted))
		batch := wanted[start:end]
		// 海量文件会跑很多批；sign/timestamp 快到期时刷新一次，避免后半段批量失败。
		if time.Since(signAt) > 2*time.Minute {
			sign, timestamp, err = fetchShareSign()
			if err != nil {
				return nil, err
			}
			signAt = time.Now()
		}
		dlURL := baiduHost + "/api/sharedownload?" + baiduRequestQueryFull(sign, timestamp, bdstoken, logid, jsToken)
		var body string
		if r := currentBaiduReverse(); r != nil {
			body, err = r.FormBodyEncrypted(timestamp, info.UK, info.ShareID, batch, sekey)
		} else {
			body, err = BaiduFormBody(timestamp, info.UK, info.ShareID, batch, sekey)
		}
		if err != nil {
			return nil, err
		}
		var status int
		var text string
		var postErr error
		for attempt := 0; attempt < 3; attempt++ {
			status, text, postErr = s.postForm(dlURL, req.ShareURL, cookies, body)
			if postErr == nil && isSuccess(status) {
				break
			}
			if attempt < 2 {
				time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
			}
		}
		if postErr != nil {
			return nil, postErr
		}
		if !isSuccess(status) {
			logf("百度 sharedownload HTTP %d，尝试转存回退", status)
			sharedownloadOK = false
			break
		}
		files, parseErr := BaiduParseResponse(text)
		switch {
		case parseErr != nil:
			logf("百度 sharedownload 解析失败：%v，尝试转存回退", parseErr)
			sharedownloadOK = false
		case len(files) < len(batch):
			logf("百度 sharedownload 只返回 %d/%d 个文件，尝试转存回退", len(files), len(batch))
			sharedownloadOK = false
		default:
			applyShareFileMetadata(files, wantedFiles)
			resolved = append(resolved, files...)
		}
		if !sharedownloadOK {
			break
		}
	}
	if sharedownloadOK && len(resolved) == len(wanted) {
		logf("百度 sharedownload 成功，%d 个文件", len(resolved))
		return resolved, nil
	}

	// 6. 回退：转存到网盘临时目录再走 PCS download（需要 BDUSS 登录态）。
	if HasBDUSS(cookies) {
		files, err := s.dlinkViaTransfer(req.ShareURL, cookies, bdstoken, info.UK, info.ShareID, wantedFiles, sekey)
		switch {
		case err != nil:
			logf("百度转存换链失败：%v", err)
		case len(files) > 0:
			logf("百度转存换链成功 %d 个文件", len(files))
			return files, nil
		default:
			logf("百度转存换链成功但文件列表为空")
		}
	}
	return nil, errors.New("sharedownload 与转存换链均失败，请检查 Cookie 是否有效或稍后重试")
}
