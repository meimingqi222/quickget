package baidu

// 百度网盘分享解析（core.ShareProvider 插件）。
//
// 协议链路：
//  1. 验证提取码后 GET /share/list?shorturl=<去掉首字符>&root=1&page=1&num=100&…
//     → share_id、uk、文件列表（fs_id/server_filename/size/isdir）；
//  2. 需要换链时 GET /share/tplconfig?surl=<完整id>&fields=sign,timestamp&view_mode=1
//     → sharedownload 使用的 sign + timestamp；
//  3. POST /api/sharedownload?…&sign=&timestamp=，表单
//     encrypt=0&type=nolimit&product=share&timestamp=&uk=&primaryid=<share_id>&fid_list=[…]
//     （带提取码的分享再带 extra={"sekey":<BDCLND 解码>}）。
//  4. 将直链交给 HTTP 引擎，按直链域名设置下载参数。
//
// 注册 BaiduReverse 后使用 encrypt=1，并在本地解析加密的 list。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

const (
	// BaiduPCSUA 是百度 PCS 直链下载用 UA：CDN 只认安卓客户端，浏览器 / 桌面 UA 都会被拒。
	BaiduPCSUA = "netdisk;P2SP;3.0.0.8;netdisk;11.12.3;ANG-AN00;android-android;10.0;JSbridge4.4.0;jointBridge;1.1.0;"
	// BaiduPCSPartSize：百度 PCS 直链单次 Range > 4MB 触发 31326 风控降速。
	BaiduPCSPartSize = 4 * 1024 * 1024

	baiduHost  = "https://pan.baidu.com"
	baiduAppID = "250528"
	// baiduErrnoNeedVcode：sharedownload 要求图形验证码（show_msg 多为"验证码输入错误"）。
	baiduErrnoNeedVcode = -20
	// baiduErrnoNeedVerify：share/verify 触发风控验证（网页版此时弹验证码框）。
	baiduErrnoNeedVerify = -62
	// baiduSaveDir 用于识别旧版留下的转存目录。
	baiduSaveDir = "/QuickGet"
	// baiduCleanupUA 是清理转存文件时用的浏览器 UA。
	baiduCleanupUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/151.0.0.0 Safari/537.36 Edg/151.0.0.0"
)

func init() {
	core.RegisterProvider(Baidu{})
	core.RegisterDirectURLRule("baidu", func(rawURL string) (string, uint64, bool) {
		if u, err := url.Parse(rawURL); err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".baidupcs.com") {
			return baiduLocatedownloadUA, BaiduPCSPartSize, true
		}
		if IsBaiduPCSURL(rawURL) {
			return BaiduPCSUA, BaiduPCSPartSize, true
		}
		return "", 0, false
	})
}

func IsBaiduPCSURL(u string) bool {
	return strings.Contains(u, "baidupcs.com") || strings.Contains(u, "pcs.baidu.com") || strings.Contains(u, "baidupcs")
}

func logf(format string, args ...any) { core.Logf(format, args...) }
func isSuccess(status int) bool       { return status >= 200 && status < 300 }

func attachCookieHeader(cookies string) http.Header {
	h := http.Header{}
	if c := strings.TrimSpace(cookies); c != "" {
		h.Set("Cookie", c)
	}
	return h
}

// CleanOrphanTransferDirs 从路径列表去重提取属于 /QuickGet/tmp/<id> 的父目录，方便整批清理。
func CleanOrphanTransferDirs(paths []string) []string {
	var dirs []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, baiduSaveDir+"/tmp/") {
			rest := strings.TrimPrefix(p, baiduSaveDir+"/tmp/")
			if slash := strings.IndexByte(rest, '/'); slash > 0 {
				dirs = append(dirs, baiduSaveDir+"/tmp/"+rest[:slash])
				continue
			}
		}
		dirs = append(dirs, p)
	}
	slices.Sort(dirs)
	return slices.Compact(dirs)
}

// baiduCookieKeep：解析只带这些 Cookie。完整页面 Cookie 里夹着统计字段，
// 偶尔会让头非法而被整段丢弃。
var baiduCookieKeep = []string{"BDUSS", "BDUSS_BFESS", "STOKEN", "BAIDUID", "BAIDUID_BFESS", "BDCLND", "PANWEB", "ndut_fmt", "pcsett"}

// BaiduShareDownloadItem 是 sharedownload 返回的单条原始记录（含目录与普通文件）。
type BaiduShareDownloadItem struct {
	FsID    string
	Name    string
	Path    string
	Size    uint64
	IsDir   bool
	IsEnum  bool
	Context string
	Dlink   string
	MD5     string
}

// BaiduReverse 是私有逆向模块的接入点：encrypt=1 请求体与加密 list 的解密。
type BaiduReverse interface {
	FormBodyEncrypted(timestamp, uk, shareID string, fids []string, sekey string) (string, error)
	ParseResponseWithDecrypt(text string) ([]core.ResolvedFile, error)
	ParseRawItemsWithDecrypt(text string) ([]BaiduShareDownloadItem, error)
}

var (
	baiduReverseMu sync.RWMutex
	baiduReverse   BaiduReverse
)

// RegisterBaiduReverse 由可选模块在 init 里调用。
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
func (Baidu) CheckLogin(cookies, ua string) (core.AccountInfo, error) {
	return BaiduCheckLogin(cookies, ua)
}
func (Baidu) Resolve(req core.NetdiskRequest, cookies, ua string) ([]core.ResolvedFile, error) {
	return BaiduResolveShare(req, cookies, ua)
}
func (Baidu) Enumerate(ctx context.Context, req core.NetdiskRequest, cookies, ua string, onProgress func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	return BaiduEnumerateShare(ctx, req, cookies, ua, onProgress)
}
func (Baidu) ResolveBatch(ctx context.Context, sess *core.ShareEnumResult, items []core.ShareEnumItem, ua string) ([]core.ResolvedFile, error) {
	return BaiduResolveBatch(ctx, sess, items, ua)
}
func (Baidu) ProbeRoot(ctx context.Context, req core.NetdiskRequest, cookies, ua string) (*core.ShareEnumResult, error) {
	return BaiduProbeShareRoot(ctx, req, cookies, ua)
}
func (Baidu) StreamEnumerate(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error {
	return BaiduStreamEnumerate(ctx, sess, req, ua, onBatch, onProgress)
}
func (Baidu) PrepareSession(ctx context.Context, req core.NetdiskRequest, cookies, ua string, meta map[string]string) (*core.ShareEnumResult, error) {
	return BaiduPrepareSession(ctx, req, cookies, ua, meta["share_id"], meta["uk"])
}

// RefreshCaptcha 为"点击刷新验证码"重新取码：sharedownload 挑战走 prod=pan，
// 提取码 verify 挑战走 prod=share（两套子系统不互通，取错答案永远过不了）。
func (Baidu) RefreshCaptcha(ctx context.Context, kind, shareURL, cookies, ua string) (string, string, error) {
	client, err := core.NewAPIHTTPClient(ua, "")
	if err != nil {
		return "", "", err
	}
	s := baiduSession{client}
	if kind == core.CaptchaKindShareDownload {
		return s.fetchShareCaptcha(ctx, shareURL, cookies, "", "")
	}
	return s.fetchShareVcode(ctx, shareURL, cookies)
}
func (Baidu) DownloadOptions(file core.ResolvedFile, rawCookies, shareURL, defaultUA string) core.HTTPDownloadOptions {
	var dlCookies string
	if file.NeedsCookies && BaiduCredentialURL(file.Dlink) {
		dlCookies = SelectBaiduCookies(rawCookies)
	}
	ua := BaiduPCSUA
	// locatedownload 返回的是 CDN 裸链；官方客户端生成与下载都用同一个 P2SP UA，
	// 且抓包中数据面不再携带 Cookie。sharedownload 的 d.pcs.baidu.com 跳转链仍走旧安卓 UA。
	if u, err := url.Parse(file.Dlink); err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".baidupcs.com") {
		ua = baiduLocatedownloadUA
		dlCookies = ""
	}
	return core.HTTPDownloadOptions{
		UA:          ua,
		Cookies:     dlCookies,
		Referer:     shareURL,
		MaxPartSize: BaiduPCSPartSize,
	}
}
func (Baidu) CleanupTransfers(_ context.Context, cookies string, paths []string) error {
	dirs := CleanOrphanTransferDirs(paths)
	return BaiduDeleteFiles(cookies, dirs)
}

var (
	_ core.ShareStreamProvider  = Baidu{}
	_ core.ShareDownloadPolicy  = Baidu{}
	_ core.ShareTransferCleaner = Baidu{}
)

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
// dedupeBaiduCookies 按 Cookie 名去重，后者覆盖前者。百度账号接口会按重复
// Cookie 的出现顺序选值；原始 Cookie 常有两个不同 STOKEN，若不折叠，旧值一旦
// 排在后面就会导致 errno=-6。Cookie 头无法表达 domain/path，重复同名本来就不该发送。
func dedupeBaiduCookies(raw string) string {
	var order []string
	values := make(map[string]string)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, _, _ := strings.Cut(part, "=")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := values[name]; !ok {
			order = append(order, name)
		}
		values[name] = part
	}
	out := make([]string, 0, len(order))
	for _, name := range order {
		out = append(out, values[name])
	}
	return strings.Join(out, "; ")
}

// normalizeBaiduBFESSCookies 保证 BAIDUID_BFESS/BDUSS_BFESS 成对出现。
// 实测 api/list 等账号接口只带其中一个会返回 errno=-6；全不带或成对带都正常。
// 分享页重定向合并 Set-Cookie 时可能出现只刷新/只收到其中一个的中间态。
func normalizeBaiduBFESSCookies(raw string) string {
	parts := strings.Split(raw, ";")
	hasID, hasBDUSS := false, false
	for _, part := range parts {
		name, _, _ := strings.Cut(strings.TrimSpace(part), "=")
		if name == "BAIDUID_BFESS" {
			hasID = true
		} else if name == "BDUSS_BFESS" {
			hasBDUSS = true
		}
	}
	if hasID == hasBDUSS {
		return strings.TrimSpace(raw)
	}
	out := parts[:0]
	for _, part := range parts {
		name, _, _ := strings.Cut(strings.TrimSpace(part), "=")
		if name == "BAIDUID_BFESS" || name == "BDUSS_BFESS" {
			continue
		}
		out = append(out, part)
	}
	return strings.Join(out, ";")
}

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
	return normalizeBaiduBFESSCookies(dedupeBaiduCookies(strings.Join(kept, "; ")))
}

func baiduCookieHeader(h http.Header, cookies string) http.Header {
	if h == nil {
		h = http.Header{}
	}
	cookies = strings.TrimSpace(cookies)
	if cookies == "" {
		return h
	}
	if !core.ValidHeaderValue(cookies) {
		logf("百度 Cookie 头无效，已丢弃")
		return h
	}
	h.Set("Cookie", cookies)
	return h
}

// baiduCookieShape 只输出 Cookie 名称/数量/长度/重复值一致性，用于诊断 errno=-6；
// 绝不输出 Cookie 值或可被反推的签名材料。
func baiduCookieShape(cookies string) string {
	type stat struct {
		count    int
		lengths  []int
		sameVals bool
		firstVal string
	}
	order := []string{"BAIDUID", "BAIDUID_BFESS", "BDUSS", "BDUSS_BFESS", "STOKEN", "BDCLND", "PANWEB"}
	stats := map[string]*stat{}
	for _, part := range strings.Split(cookies, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		st := stats[name]
		if st == nil {
			st = &stat{sameVals: true, firstVal: value}
			stats[name] = st
		} else if st.firstVal != value {
			st.sameVals = false
		}
		st.count++
		st.lengths = append(st.lengths, len(value))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "total=%d", len(cookies))
	for _, name := range order {
		st := stats[name]
		if st == nil {
			continue
		}
		fmt.Fprintf(&b, " %s=x%d len=%v", name, st.count, st.lengths)
		if st.count > 1 {
			fmt.Fprintf(&b, " same=%t", st.sameVals)
		}
	}
	return b.String()
}

func baiduCookieNamed(cookies, name string) bool {
	for _, pair := range strings.Split(cookies, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if ok && key == name && strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

func mergeBaiduJarCookies(base string, jar []*http.Cookie) string {
	base = normalizeBaiduBFESSCookies(dedupeBaiduCookies(base))
	if len(jar) == 0 {
		return base
	}
	jarValues := make(map[string]string, len(jar))
	for _, c := range jar {
		if c != nil && c.Name != "" && c.Value != "" {
			jarValues[c.Name] = c.Value
		}
	}
	seen := make(map[string]bool)
	var out []string
	for _, part := range strings.Split(base, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, _, _ := strings.Cut(part, "=")
		if value, ok := jarValues[name]; ok {
			part = name + "=" + value
		}
		seen[name] = true
		out = append(out, part)
	}
	for _, c := range jar {
		if c == nil || c.Name == "" || c.Value == "" || seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		out = append(out, c.Name+"="+c.Value)
	}
	return normalizeBaiduBFESSCookies(dedupeBaiduCookies(strings.Join(out, "; ")))
}

func (s baiduSession) mergedCookies(rawURL, referer, cookies string) string {
	return mergeBaiduJarCookies(core.MergedShareCookies(referer, cookies), s.client.Cookies(rawURL))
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
// 百度约定分享 id 以 `1` 开头，share/list 的 shorturl 参数要去掉这第一个字符：
// `/s/1AbcDef` → tpl `1AbcDef`，shorturl `AbcDef`。
// `/share/init?surl=AbcDef` 的 surl 不带 `1`，tplconfig 需要补上。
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
	// 百度分享 id 首字符是链接版本/类型前缀（旧版多为 `1`，新版多文件分享可能是 `5`），
	// /share/list 的 shorturl 参数一律去掉首字符。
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
			if decoded := core.PercentDecodeLossy(v); decoded != "" {
				return decoded, true
			}
		}
	}
	return "", false
}

type baiduSession struct {
	client *core.HTTPClient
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
	return s.getRawCtx(context.Background(), u, referer, cookies)
}

func (s baiduSession) getRawCtx(ctx context.Context, u, referer, cookies string) (string, error) {
	h := http.Header{
		"Referer":          {referer},
		"X-Requested-With": {"XMLHttpRequest"},
		"Accept":           {"application/json, text/plain, */*"},
	}
	resp, err := s.client.Do(core.Request{Ctx: ctx, URL: u, Header: baiduCookieHeader(h, s.mergedCookies(u, referer, cookies)), Timeout: 20 * time.Second})
	if err != nil {
		return "", fmt.Errorf("请求失败：%w", err)
	}
	core.AbsorbShareCookies(referer, resp.Cookies())
	text, err := resp.Text()
	if err != nil {
		return "", fmt.Errorf("读取响应失败：%w", err)
	}
	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("百度网盘返回 HTTP %s", resp.Status)
	}
	return text, nil
}

func (s baiduSession) getJSON(u, referer, cookies string) (map[string]any, error) {
	return s.getJSONCtx(context.Background(), u, referer, cookies)
}

var errBaiduNonJSON = errors.New("百度网盘返回了非 JSON 响应")

func (s baiduSession) getJSONCtx(ctx context.Context, u, referer, cookies string) (map[string]any, error) {
	text, err := s.getRawCtx(ctx, u, referer, cookies)
	if err != nil {
		return nil, err
	}
	v, err := decodeJSON(text)
	if err != nil {
		return nil, errBaiduNonJSON
	}
	return v, nil
}

func (s baiduSession) fetchHTML(u, cookies string) (string, bool) {
	return s.fetchHTMLCtx(context.Background(), u, cookies)
}

func (s baiduSession) fetchHTMLCtx(ctx context.Context, u, cookies string) (string, bool) {
	h := http.Header{"Accept": {"text/html,application/xhtml+xml"}}
	resp, err := s.client.Do(core.Request{Ctx: ctx, URL: u, Header: baiduCookieHeader(h, s.mergedCookies(u, u, cookies)), Timeout: 20 * time.Second})
	if err != nil {
		return "", false
	}
	core.AbsorbShareCookies(u, resp.Cookies())
	text, err := resp.Text()
	if err != nil || !isSuccess(resp.StatusCode) {
		return "", false
	}
	return text, true
}

func (s baiduSession) postForm(u, referer, cookies, body string) (int, string, error) {
	return s.postFormCtx(context.Background(), u, referer, cookies, body)
}

func (s baiduSession) postFormCtx(ctx context.Context, u, referer, cookies, body string) (int, string, error) {
	h := http.Header{
		"Referer":          {referer},
		"Origin":           {baiduHost},
		"X-Requested-With": {"XMLHttpRequest"},
		"Content-Type":     {"application/x-www-form-urlencoded"},
	}
	resp, err := s.client.Do(core.Request{Ctx: ctx, Method: http.MethodPost, URL: u, Header: baiduCookieHeader(h, s.mergedCookies(u, referer, cookies)), Body: body, Timeout: 30 * time.Second})
	if err != nil {
		return 0, "", fmt.Errorf("请求失败：%w", err)
	}
	core.AbsorbShareCookies(referer, resp.Cookies())
	text, err := resp.Text()
	if err != nil {
		return 0, "", fmt.Errorf("读取响应失败：%w", err)
	}
	return resp.StatusCode, text, nil
}

func (s baiduSession) postJSON(u, referer, cookies, body string) (map[string]any, error) {
	return s.postJSONCtx(context.Background(), u, referer, cookies, body)
}

func (s baiduSession) postJSONCtx(ctx context.Context, u, referer, cookies, body string) (map[string]any, error) {
	status, text, err := s.postFormCtx(ctx, u, referer, cookies, body)
	if err != nil {
		return nil, err
	}
	if !isSuccess(status) {
		return nil, fmt.Errorf("百度网盘返回 HTTP %d %s", status, http.StatusText(status))
	}
	v, err := decodeJSON(text)
	if err != nil {
		return nil, fmt.Errorf("百度网盘返回了非 JSON 响应：%s", core.TruncateHead(text, 200))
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
// vcode/vcodeStr 是图形验证码答案与配套串（网页版验证弹窗同款参数）；errno 原样返回
// 供调用方识别 -62 风控验证码。
func (s baiduSession) verifySharePwd(surl, pwd, bdstoken, logid, referer, cookies, vcode, vcodeStr string) (string, int64) {
	if strings.TrimSpace(pwd) == "" {
		return "", 0
	}
	u := fmt.Sprintf("%s/share/verify?t=%d&surl=%s&channel=chunlei&web=1&app_id=%s", baiduHost, time.Now().UnixMilli(), BaiduEnc(surl), baiduAppID)
	if bdstoken != "" {
		u += "&bdstoken=" + BaiduEnc(bdstoken)
	}
	if logid != "" {
		u += "&logid=" + BaiduEnc(logid)
	}
	u += "&clienttype=0"
	body := "pwd=" + BaiduEnc(pwd)
	if vcode != "" {
		body += "&vcode=" + BaiduEnc(vcode) + "&vcode_str=" + BaiduEnc(vcodeStr)
	} else {
		body += "&vcode=&vcode_str="
	}
	status, text, err := s.postForm(u, referer, cookies, body)
	switch {
	case err != nil:
		logf("百度 share/verify 请求失败：%v", err)
		return "", -1
	case !isSuccess(status):
		logf("百度 share/verify HTTP %d", status)
		return "", -1
	}
	v, err := decodeJSON(text)
	if err != nil {
		return "", -1
	}
	errno, _ := BaiduErrnoOf(v)
	randsk, _ := v["randsk"].(string)
	if randsk == "" {
		logf("百度 share/verify 未返回 randsk：errno=%d %s", errno, core.TruncateHead(text, 200))
		return "", errno
	}
	logf("百度 share/verify 获取新 randsk")
	return randsk, 0
}

// fetchShareVcode 取图形验证码（prod=share，与网页版分享页验证码同源）。
// 返回的 vcode 串在提交答案时作 vcode_str 原样回传；img 是 genimage 图片地址。
// 注意每调一次都会生成并废弃上一个码，不可重复拉取。
func (s baiduSession) fetchShareVcode(ctx context.Context, referer, cookies string) (vcodeStr, imgURL string, err error) {
	u := fmt.Sprintf("%s/api/getvcode?prod=share&t=%d&channel=chunlei&web=1&app_id=%s&clienttype=0", baiduHost, time.Now().UnixMilli(), baiduAppID)
	v, err := s.getJSONCtx(ctx, u, referer, cookies)
	if err != nil {
		return "", "", err
	}
	if errno, _ := BaiduErrnoOf(v); errno != 0 {
		return "", "", baiduErrnoErrorShow(v, errno)
	}
	vcodeStr, _ = JSONAsString(v["vcode"])
	imgURL, _ = v["img"].(string)
	if vcodeStr == "" || imgURL == "" {
		return "", "", errors.New("getvcode 响应缺少 vcode/img")
	}
	return vcodeStr, imgURL, nil
}

// fetchShareCaptcha 取 sharedownload 用的图形验证码：网页版实测走
// getvcode?prod=pan（非 prod=share/getcaptcha，那是另一套不互通的子系统），
// 且 query 必须带 bdstoken 与 logid。返回的 img 是完整 genimage 图片地址。
func (s baiduSession) fetchShareCaptcha(ctx context.Context, referer, cookies, bdstoken, logid string) (vcodeStr, imgURL string, err error) {
	u := fmt.Sprintf("%s/api/getvcode?prod=pan&t=%d&channel=chunlei&web=1&app_id=%s&clienttype=0", baiduHost, time.Now().UnixMilli(), baiduAppID)
	if bdstoken != "" {
		u += "&bdstoken=" + BaiduEnc(bdstoken)
	}
	if logid != "" {
		u += "&logid=" + BaiduEnc(logid)
	}
	v, err := s.getJSONCtx(ctx, u, referer, cookies)
	if err != nil {
		return "", "", err
	}
	if errno, _ := BaiduErrnoOf(v); errno != 0 {
		return "", "", baiduErrnoErrorShow(v, errno)
	}
	vcodeStr, _ = JSONAsString(v["vcode"])
	imgURL, _ = v["img"].(string)
	if vcodeStr == "" || imgURL == "" {
		return "", "", errors.New("getvcode 响应缺少 vcode/img")
	}
	return vcodeStr, imgURL, nil
}

// captchaChallenge 统一构造验证码挑战错误：取新码并包装成 core.CaptchaError。
// 取码失败时降级为普通错误（原因通常是 Cookie 失效）。
func (s baiduSession) captchaChallenge(ctx context.Context, referer, cookies string, cause error) error {
	vcodeStr, img, err := s.fetchShareVcode(ctx, referer, cookies)
	if err != nil {
		return fmt.Errorf("需要输入验证码，且获取验证码图片失败：%v", err)
	}
	return &core.CaptchaError{VcodeStr: vcodeStr, ImgURL: img, Kind: core.CaptchaKindShareVerify, Err: cause}
}

// captchaChallengeForDownload 为 sharedownload -20 构造挑战：走 prod=pan 的 getvcode 取码。
func (s baiduSession) captchaChallengeForDownload(ctx context.Context, sess *baiduState, cause error) error {
	vcodeStr, img, err := s.fetchShareCaptcha(ctx, sess.ShareURL, sess.Cookies, sess.Bdstoken, sess.Logid)
	if err != nil {
		return fmt.Errorf("需要输入验证码，且获取验证码图片失败：%v", err)
	}
	return &core.CaptchaError{VcodeStr: vcodeStr, ImgURL: img, Kind: core.CaptchaKindShareDownload, Err: cause}
}

// baiduErrnoOfJSON 解析 JSON 响应里的 errno；解析失败返回 -1。
func baiduErrnoOfJSON(text string) int64 {
	v, err := decodeJSON(text)
	if err != nil {
		return -1
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return -1
	}
	return errno
}

// baiduErrnoErrorShow 生成带服务端 show_msg 的错误：百度常把真实原因放在
// show_msg（如 errno=2 实为"文件已存在"），通用 errno 文案容易误导。
func baiduErrnoErrorShow(v map[string]any, errno int64) error {
	msg := BaiduErrnoMessage(errno)
	if sm, _ := v["show_msg"].(string); sm != "" && !strings.Contains(msg, sm) {
		msg += "：" + sm
	}
	return errors.New(msg)
}

// fetchBdstoken 取 bdstoken（CSRF）。失败不影响主流程。
func (s baiduSession) fetchBdstoken(referer, cookies string) string {
	// 优先：分享页 HTML 的 yunData 里带 bdstoken，即使登录接口被风控也能拿到。
	if html, ok := s.fetchHTML(referer, cookies); ok {
		if token, ok := bdstokenFromHTML(html); ok {
			logf("百度 bdstoken 从分享页 yunData 提取成功")
			return token
		}
		logf("百度 bdstoken：分享页 HTML 已获取但未提取到字段（bytes=%d）", len(html))
	} else {
		logf("百度 bdstoken：分享页 HTML 获取失败")
	}
	// 回退：gettemplatevariable 接口（需登录态）。
	u := baiduHost + "/api/gettemplatevariable?clienttype=0&web=1&app_id=" + baiduAppID + "&fields=%5B%22bdstoken%22%5D"
	v, err := s.getJSON(u, referer, cookies)
	if err != nil {
		logf("百度 bdstoken：gettemplatevariable 失败：%v", err)
	} else {
		for _, key := range []string{"data", "result"} {
			if m, ok := v[key].(map[string]any); ok {
				if t, ok := m["bdstoken"].(string); ok && t != "" {
					logf("百度 bdstoken 从 gettemplatevariable 提取成功")
					return t
				}
			}
		}
		errno, _ := BaiduErrnoOf(v)
		_, hasData := v["data"].(map[string]any)
		_, hasResult := v["result"].(map[string]any)
		logf("百度 bdstoken：gettemplatevariable 未返回字段（errno=%d data=%t result=%t）", errno, hasData, hasResult)
	}
	// 最后回退到网盘首页 HTML。分享页字段偶尔为空或页面结构变化时，
	// disk/main 仍会在 yunData/模板数据中给出同一个 CSRF token。
	if html, ok := s.fetchHTML(baiduHost+"/disk/main", cookies); ok {
		if token, ok := bdstokenFromHTML(html); ok {
			logf("百度 bdstoken 从 disk/main 提取成功")
			return token
		}
		logf("百度 bdstoken：disk/main HTML 已获取但未提取到字段（bytes=%d）", len(html))
	} else {
		logf("百度 bdstoken：disk/main HTML 获取失败")
	}
	return ""
}

func BaiduErrnoError(errno int64) error { return errors.New(BaiduErrnoMessage(errno)) }

// ParseTplconfig 读取网页签名接口返回的 sign 和 timestamp。
func ParseTplconfig(v map[string]any) (sign, ts string, err error) {
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return "", "", err
	}
	if errno != 0 {
		return "", "", BaiduErrnoError(errno)
	}
	data, ok := v["result"].(map[string]any)
	if !ok {
		data, ok = v["data"].(map[string]any)
	}
	if !ok {
		return "", "", errors.New("tplconfig 缺少 result/data 字段")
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
	// CurTotal 是当前目录总条目数；部分响应会返回，可用于并行翻页。
	CurTotal int
}

type ShareFile struct {
	FsID  string
	Name  string
	Path  string
	MD5   string
	Size  uint64
	IsDir bool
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
		pathStr, _ := item["path"].(string)
		md5Str, _ := item["md5"].(string)
		info.Files = append(info.Files, ShareFile{
			FsID:  fsID,
			Name:  name,
			Path:  pathStr,
			MD5:   md5Str,
			Size:  jsonUint(item["size"]),
			IsDir: isDir == "1",
		})
	}
	return info, nil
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
	if decoded, err := url.PathUnescape(v); err == nil {
		v = decoded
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
		for end < len(rest) && core.IsHex(rest[end]) {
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
func BaiduParseResponse(text string) ([]core.ResolvedFile, error) {
	v, err := decodeJSON(text)
	if err != nil {
		return nil, err
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		logf("百度 sharedownload errno=%d：%s", errno, core.TruncateHead(text, 400))
		return nil, baiduErrnoErrorShow(v, errno)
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
		logf("百度 sharedownload 缺少 list 字段：%s", core.TruncateHead(text, 400))
		return nil, errors.New("百度网盘响应缺少 list 字段（接口可能改版）")
	}
	return BaiduParseDlinkItems(list)
}

// BaiduParseRawItems 从 sharedownload list 数组提取原始条目（保留目录 isdir/isenum/context/path 与普通文件 dlink）。
func BaiduParseRawItems(list []any) []BaiduShareDownloadItem {
	out := make([]BaiduShareDownloadItem, 0, len(list))
	for _, raw := range list {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		fsID, _ := JSONAsString(item["fs_id"])
		isDir, _ := JSONAsString(item["isdir"])
		isEnum, _ := JSONAsString(item["isenum"])
		name, _ := item["server_filename"].(string)
		pathStr, _ := item["path"].(string)
		ctxStr, _ := item["context"].(string)
		md5Str, _ := item["md5"].(string)
		dlink, _ := item["dlink"].(string)
		dlink = strings.ReplaceAll(dlink, "&amp;", "&")
		if name == "" && strings.HasPrefix(dlink, "http") {
			name = BaiduFallbackName(dlink)
		}
		out = append(out, BaiduShareDownloadItem{
			FsID:    fsID,
			Name:    name,
			Path:    pathStr,
			Size:    jsonUint(item["size"]),
			IsDir:   isDir == "1",
			IsEnum:  isEnum == "1",
			Context: ctxStr,
			Dlink:   dlink,
			MD5:     md5Str,
		})
	}
	return out
}

// BaiduCredentialURL 只允许把百度会话 Cookie 发往 baidu.com 及其子域，
// 防止服务端异常或外链重定向时把 BDUSS 泄露到非百度域名。
func BaiduCredentialURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "baidu.com" || strings.HasSuffix(host, ".baidu.com")
}

// BaiduRawItemsToResolved 从原始 sharedownload 条目过滤出带有效 HTTP dlink 的文件。
func BaiduRawItemsToResolved(items []BaiduShareDownloadItem) ([]core.ResolvedFile, error) {
	expiresAt := time.Now().Unix() + baiduDlinkValidSecs
	var out []core.ResolvedFile
	for _, it := range items {
		if it.IsDir || !strings.HasPrefix(it.Dlink, "http") {
			continue
		}
		name := it.Name
		if name == "" {
			name = BaiduFallbackName(it.Dlink)
		}
		out = append(out, core.ResolvedFile{
			Dlink:        it.Dlink,
			Filename:     name,
			Size:         it.Size,
			FsID:         it.FsID,
			NeedsCookies: BaiduCredentialURL(it.Dlink),
			ExpiresAt:    expiresAt,
		})
	}
	if len(out) == 0 {
		return nil, errors.New("sharedownload 响应中没有可下载的文件")
	}
	return out, nil
}

// BaiduParseRawResponse 解析 sharedownload 响应为原始条目列表（支持加密 list 自动交给逆向模块解密）。
func BaiduParseRawResponse(text string) ([]BaiduShareDownloadItem, error) {
	v, err := decodeJSON(text)
	if err != nil {
		return nil, err
	}
	errno, err := BaiduErrnoOf(v)
	if err != nil {
		return nil, err
	}
	if errno != 0 {
		logf("百度 sharedownload errno=%d：%s", errno, core.TruncateHead(text, 400))
		return nil, baiduErrnoErrorShow(v, errno)
	}
	if s, ok := v["list"].(string); ok && s != "" {
		if r := currentBaiduReverse(); r != nil {
			return r.ParseRawItemsWithDecrypt(text)
		}
		logf("百度 sharedownload 返回加密 list（长度 %d），未启用逆向模块", len(s))
		return nil, errors.New("服务端返回了加密直链列表。请启用 baidureverse 构建后重试；若持续出现，请在浏览器里打开该分享页确认可正常下载")
	}
	list, ok := v["list"].([]any)
	if !ok {
		logf("百度 sharedownload 缺少 list 字段：%s", core.TruncateHead(text, 400))
		return nil, errors.New("百度网盘响应缺少 list 字段（接口可能改版）")
	}
	return BaiduParseRawItems(list), nil
}

// BaiduParseDlinkItems 从 dlink item 数组提取 core.ResolvedFile 列表。
func BaiduParseDlinkItems(list []any) ([]core.ResolvedFile, error) {
	return BaiduRawItemsToResolved(BaiduParseRawItems(list))
}

func BaiduFallbackName(dlink string) string {
	path := core.BeforeQuery(dlink)
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:]
	}
	return core.PercentDecodeLossy(path)
}

func queryWithToken(base, bdstoken string) string {
	if t := strings.TrimSpace(bdstoken); t != "" {
		return base + "&bdstoken=" + BaiduEnc(t)
	}
	return base
}

// ensureSaveDir 在网盘创建目录（已存在则视为成功）。path 须是绝对路径。
// BaiduDeleteFiles 删除网盘里的文件/目录，用于下载完成后清理转存的临时文件。
// 失败会返回错误，让调用方保留任务里的清理信息并在下次启动时重试。
func BaiduDeleteFiles(cookies string, paths []string) error {
	return BaiduDeleteFilesWithToken(cookies, paths, "")
}

// BaiduDeleteFilesWithToken 与 BaiduDeleteFiles 相同，但允许调用方传入刚完成
// 转存的 bdstoken，避免每个文件都重新探测 CSRF token。
func BaiduDeleteFilesWithToken(cookies string, paths []string, token string) error {
	if len(paths) == 0 {
		return nil
	}
	trimmed := SelectBaiduCookies(cookies)
	client, err := core.NewAPIHTTPClient(baiduCleanupUA, "")
	if err != nil {
		logf("百度清理：构建 client 失败：%v", err)
		return fmt.Errorf("构建 client 失败：%v", err)
	}
	s := baiduSession{client}
	bdstoken := strings.TrimSpace(token)
	if bdstoken == "" {
		bdstoken = s.fetchBdstoken(baiduHost+"/disk/main", trimmed)
	}
	// 官方网页抓包删除目录使用 async=2：服务端异步执行，接口立即返回 taskid。
	// async=0 会等待递归删除完成；转存批量文件较多时容易 30s 超时，留下孤儿目录。
	u := queryWithToken(baiduHost+"/api/filemanager?opera=delete&async=2&onnest=fail&newVerify=1&channel=chunlei&clienttype=0&web=1&app_id="+baiduAppID, bdstoken)
	h := http.Header{
		"User-Agent":   {"netdisk;12.24.6;piano;android-android;16;JSbridge4.4.0;jointBridge;1.1.0"},
		"Referer":      {"https://yun.baidu.com/disk/main"},
		"Origin":       {"https://pan.baidu.com"},
		"Content-Type": {"application/x-www-form-urlencoded; charset=UTF-8"},
	}
	body := "filelist=" + BaiduEnc(jsonText(paths))
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			logf("百度清理瞬时失败，第 %d 次重试", attempt+1)
			time.Sleep(time.Duration(500*(attempt+1)) * time.Millisecond)
		}
		resp, err := s.client.Do(core.Request{Method: http.MethodPost, URL: u, Header: baiduCookieHeader(h, trimmed), Body: body, Timeout: 15 * time.Second})
		if err != nil {
			lastErr = err
			if isBaiduTransientNetworkErr(err) {
				continue
			}
			logf("百度清理失败：%v", err)
			return err
		}
		text, err := resp.Text()
		if err != nil {
			lastErr = err
			if isBaiduTransientNetworkErr(err) {
				continue
			}
			logf("百度清理失败：%v", err)
			return err
		}
		if !isSuccess(resp.StatusCode) {
			lastErr = fmt.Errorf("百度清理 HTTP %d", resp.StatusCode)
			if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
				continue
			}
			return lastErr
		}
		v, err := decodeJSON(text)
		if err != nil {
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
	logf("百度清理失败：%v", lastErr)
	return lastErr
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
		return "需要输入验证码（账号触发风控，完成验证码验证后重试）"
	case -33:
		return "该分享需要提取码，请先在浏览器里打开并输入提取码"
	case -21:
		return "分享已失效或被下架（share/list errno=-21，请让分享者重新分享）"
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
func ParseMembership(v map[string]any) core.AccountInfo {
	if n, ok := v["error_code"].(json.Number); !ok || n.String() != "0" {
		return core.AccountInfo{Speed: core.SpeedThrottled}
	}
	// detail_cluster: "svip" / "vip" / 空；免费账号 current_product 可能为 null。
	var cluster string
	if p, ok := v["current_product"].(map[string]any); ok {
		cluster, _ = p["detail_cluster"].(string)
	}
	switch cluster {
	case "svip", "svip10":
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedFull, Label: "SVIP"}
	case "vip":
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedBoosted, Label: "会员"}
	}
	return core.AccountInfo{LoggedIn: true, Speed: core.SpeedThrottled}
}

// BaiduCheckLogin 探测当前登录身份。网络失败不致命：调用方按 Unknown 继续解析。
func BaiduCheckLogin(cookies, ua string) (core.AccountInfo, error) {
	cookies = SelectBaiduCookies(cookies)
	if !HasBDUSS(cookies) {
		return core.AccountInfo{Speed: core.SpeedThrottled}, nil
	}
	client, err := core.NewAPIHTTPClient(ua, "")
	if err != nil {
		return core.AccountInfo{}, err
	}
	h := http.Header{"Referer": {baiduHost + "/"}, "X-Requested-With": {"XMLHttpRequest"}}
	resp, err := client.Do(core.Request{
		Method:  http.MethodPost,
		URL:     baiduHost + "/rest/2.0/membership/user?channel=chunlei&clienttype=0&web=1&app_id=" + baiduAppID,
		Header:  baiduCookieHeader(h, cookies),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return core.AccountInfo{}, fmt.Errorf("请求失败：%w", err)
	}
	text, err := resp.Text()
	if err != nil {
		return core.AccountInfo{}, fmt.Errorf("读取响应失败：%w", err)
	}
	if !isSuccess(resp.StatusCode) {
		return core.AccountInfo{}, fmt.Errorf("百度网盘返回 HTTP %s", resp.Status)
	}
	v, err := decodeJSON(text)
	if err != nil {
		return core.AccountInfo{}, err
	}
	return ParseMembership(v), nil
}

// BaiduResolveShare 完整解析：分享链接 + 浏览器 Cookie → 明文 dlink 列表。
// 支持单文件、多文件与嵌套文件夹（自动递归展开目录并分批换链）。
func BaiduResolveShare(req core.NetdiskRequest, rawCookies, ua string) ([]core.ResolvedFile, error) {
	ctx := context.Background()
	sess, err := BaiduEnumerateShare(ctx, req, rawCookies, ua, nil)
	if err != nil {
		return nil, err
	}
	return BaiduResolveBatch(ctx, sess, sess.Files, ua)
}
