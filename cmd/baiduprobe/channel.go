//go:build baiduprobe

package main

// 百度网盘"原生客户端"通道（netdisk 8.10.5.101 PC，clienttype=8/9）协议实现。
//
// 与网页分享页通道（clienttype=0 + tplconfig sign + /api/sharedownload）不同，
// 原生通道的三个关键点来自真实客户端抓包：
//
//	1. POST /share/verify?clienttype=8&devuid=…&win64=1&rand=…&time=…&rand2=…&logid=…
//	   body pwd=…  → errno 0 + randsk，并 Set-Cookie BDCLND（网页通道此处易吃 -62）
//	2. POST /share/list?clienttype=8&…&shorturl=…&root=1&num=100
//	   → list[i].dlink 直接可用，无需 tplconfig/sharedownload，因此没有 -20 验证码这一关
//	3. POST https://d.pcs.baidu.com/rest/2.0/pcs/file?…&method=locatedownload&fid=…&path=…
//	   → urls / bakurls / encrypt_key / iv（P2SP 定位下载，多源 + 备源）
//
// 本文件只做"发请求 + 解析"，不含持久化；探针与后续 provider 集成共用。

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	panHost = "https://pan.baidu.com"
	pcsHost = "https://d.pcs.baidu.com"
	baiduID = "250528"

	clientChannel = "00000000000000000000000040000001"
	clientVersion = "8.10.5.101"
	p2pVersion    = "3.0.20.248"

	clientUA = "netdisk;8.10.5.101;PC;PC-Windows;10.0.26200;WindowsBaiduYunGuanJia"
	pcsUA    = "netdisk;P2SP;3.0.20.248;netdisk;8.10.5.101;PC;PC-Windows;10.0.26200;WindowsBaiduYunGuanJia"
)

// identity 是客户端安装态指纹。真实客户端在安装时生成一次并长期复用，
// 这里用固定种子派生，保证同一部署始终是同一"设备"。
type identity struct {
	DevUID   string
	DeviceID string
}

func defaultIdentity() identity {
	sum := sha1.Sum([]byte("baidu-share-native-channel-v1"))
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	return identity{
		DevUID:   "BDIMXV2-O_" + h[:32] + "-C_0-D_0000_0000_0000_0001_" + h[:4] + "_" + h[4:8] + "_" + h[8:12] + "_" + h[12:16] + ".-M_" + h[16:28] + "-V_" + h[28:36],
		DeviceID: strconv.FormatUint(uint64(sum[0])<<40|uint64(sum[1])<<32|uint64(sum[2])<<24|uint64(sum[3])<<16|uint64(sum[4])<<8|uint64(sum[5]), 10),
	}
}

// channel 是一次会话的客户端通道：自己维护 Cookie 串（合并 Set-Cookie），
// 不依赖 http.CookieJar，便于把 BDCLND 精确带到后续请求。
type channel struct {
	id     identity
	http   *http.Client
	cookie string
}

func newChannel(id identity, cookie string) *channel {
	return &channel{
		id:     id,
		http:   &http.Client{Timeout: 30 * time.Second},
		cookie: strings.TrimSpace(cookie),
	}
}

func randHexBytes(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// clientParams 复刻客户端公共 query：clienttype/channel/version/devuid/win64/rand/time/rand2/vip/logid。
func (c *channel) clientParams(clientType string, extra url.Values) url.Values {
	v := url.Values{}
	now := time.Now().Unix()
	ts := strconv.FormatInt(now, 10)
	v.Set("clienttype", clientType)
	v.Set("channel", clientChannel)
	v.Set("version", clientVersion)
	v.Set("devuid", c.id.DevUID)
	v.Set("win64", "1")
	v.Set("rand", randHexBytes(20))
	v.Set("time", ts)
	v.Set("rand2", randHexBytes(20))
	v.Set("vip", "2")
	v.Set("logid", base64.StdEncoding.EncodeToString([]byte(ts+","+strconv.Itoa(1000+mrand.Intn(90000)))))
	for k, vs := range extra {
		for _, s := range vs {
			v.Set(k, s)
		}
	}
	return v
}

// mergeSetCookies 把响应里的 Set-Cookie 合并进会话 Cookie 串（BDCLND 靠它带过来）。
func (c *channel) mergeSetCookies(resp *http.Response) {
	for _, ck := range resp.Cookies() {
		if ck == nil || ck.Name == "" || ck.Value == "" {
			continue
		}
		var parts []string
		replaced := false
		for _, pair := range strings.Split(c.cookie, ";") {
			p := strings.TrimSpace(pair)
			if p == "" {
				continue
			}
			name, _, _ := strings.Cut(p, "=")
			if strings.EqualFold(strings.TrimSpace(name), ck.Name) {
				if !replaced {
					parts = append(parts, ck.Name+"="+ck.Value)
					replaced = true
				}
				continue
			}
			parts = append(parts, p)
		}
		if !replaced {
			parts = append(parts, ck.Name+"="+ck.Value)
		}
		c.cookie = strings.Join(parts, "; ")
	}
}

func (c *channel) do(ctx context.Context, method, rawURL, body, ua, referer, cookie string) (map[string]any, string, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rdr)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	if referer != "" {
		req.Header.Set("Referer", referer)
		// 网页形态的分享接口要求同源 XHR 头；缺这两个头部百度会直接回 errno=2。
		if strings.Contains(referer, "/s/") || strings.Contains(referer, "/share/") {
			req.Header.Set("Origin", panHost)
			req.Header.Set("X-Requested-With", "XMLHttpRequest")
			req.Header.Set("Sec-Fetch-Dest", "empty")
			req.Header.Set("Sec-Fetch-Mode", "cors")
			req.Header.Set("Sec-Fetch-Site", "same-origin")
		}
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	c.mergeSetCookies(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	text := string(raw)
	if resp.StatusCode != http.StatusOK {
		return nil, text, fmt.Errorf("HTTP %s", resp.Status)
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil || v == nil {
		return nil, text, errors.New("非 JSON 响应")
	}
	return v, text, nil
}

func jsonErrno(v map[string]any) int64 {
	if n, ok := v["errno"].(json.Number); ok {
		i, _ := n.Int64()
		return i
	}
	return -1
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	}
	return ""
}

func itemSize(m map[string]any) uint64 {
	switch v := m["size"].(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil && i > 0 {
			return uint64(i)
		}
	case string:
		// 原生通道（clienttype=8）把 size 序列化成字符串。
		if u, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			return u
		}
	}
	return 0
}

// VerifyPwd 对应 POST /share/verify?clienttype=8…，返回 errno 与是否拿到 randsk/BDCLND。
func (c *channel) VerifyPwd(ctx context.Context, listSurl, pwd string) (errno int64, hasRandsk bool, err error) {
	q := c.clientParams("8", url.Values{
		"surl": {listSurl},
		"bioc": {"1"},
	})
	u := panHost + "/share/verify?" + encodeForm(q)
	v, text, err := c.do(ctx, http.MethodPost, u, "pwd="+url.QueryEscape(pwd), clientUA, panHost+"/", c.cookie)
	if err != nil {
		return -1, false, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	_, randsk := v["randsk"]
	return jsonErrno(v), randsk && asString(v["randsk"]) != "", nil
}

// shareMeta 是 share/list 顶层返回的分享身份（locatedownload 需要 shareid）。
type shareMeta struct{ ShareID, UK string }

type clientItem struct {
	FsID  string
	Name  string
	Path  string
	Dlink string
	Size  uint64
	IsDir bool
	Raw   map[string]any // 原始条目：供探针 -dump 看字段结构
}

// ListDir 对应 POST /share/list?clienttype=8…；root=1 拉顶层，dir 非空时拉子目录。
// 关键差异：这一接口的响应里直接带 dlink，不需要 tplconfig/sharedownload。
func (c *channel) ListDir(ctx context.Context, listSurl, dir string) ([]clientItem, shareMeta, int64, error) {
	extra := url.Values{
		"shorturl":   {listSurl},
		"page":       {"1"},
		"num":        {"100"},
		"order":      {"name"},
		"desc":       {"1"},
		"newpreview": {"1"},
	}
	if strings.TrimSpace(dir) == "" {
		extra.Set("root", "1")
	} else {
		extra.Set("dir", dir)
	}
	u := panHost + "/share/list?" + encodeForm(c.clientParams("8", extra))
	v, text, err := c.do(ctx, http.MethodPost, u, "", clientUA, panHost+"/", c.cookie)
	if err != nil {
		return nil, shareMeta{}, -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	meta := shareMeta{ShareID: asString(v["shareid"]), UK: asString(v["uk"])}
	errno := jsonErrno(v)
	if errno != 0 {
		return nil, meta, errno, nil
	}
	list, _ := v["list"].([]any)
	items := make([]clientItem, 0, len(list))
	for _, raw := range list {
		it, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		isdir := asString(it["isdir"])
		items = append(items, clientItem{
			FsID:  asString(it["fs_id"]),
			Name:  asString(it["server_filename"]),
			Path:  asString(it["path"]),
			Dlink: asString(it["dlink"]),
			Size:  itemSize(it),
			IsDir: isdir == "1",
			Raw:   it,
		})
	}
	return items, meta, 0, nil
}

// dlinkInfo 是从直链里拆出来的 locatedownload 必需参数。
type dlinkInfo struct {
	Raw     string
	Path    string // /file/<path> 的最后一段
	FID     string
	Sign    string // 已百分号解码
	Dstime  string
	R       string
	ShareID string
	Vuk     string
	Expires string
	RT      string
}

func parseDlink(raw string) (dlinkInfo, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return dlinkInfo{}, fmt.Errorf("直链解析失败：%w", err)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return dlinkInfo{}, fmt.Errorf("直链参数解析失败：%w", err)
	}
	p := strings.TrimPrefix(u.Path, "/file/")
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return dlinkInfo{}, errors.New("直链里没有 path 段")
	}
	return dlinkInfo{
		Raw:     raw,
		Path:    p,
		FID:     q.Get("fid"),
		Sign:    q.Get("sign"),
		Dstime:  q.Get("dstime"),
		R:       q.Get("r"),
		ShareID: q.Get("shareid"),
		Vuk:     q.Get("vuk"),
		Expires: q.Get("expires"),
		RT:      q.Get("rt"),
	}, nil
}

// locateResult 是 locatedownload 的关键返回。
type locateResult struct {
	URLs       []string
	BakURLs    []string
	EncryptKey string
	Iv         string
	Errno      int64
	Raw        map[string]any
}

// locateInput 是 locatedownload 需要的参数。原生通道拿不到带 sign 的 dlink 时，
// 用 fid（<uk>-<appid>-<fs_id>）+ shareid 直接试，sign/path 可能可省。
type locateInput struct {
	FID     string
	Path    string
	ShareID string
	Vuk     string
	Sign    string
	Dstime  string
	R       string
	Expires string
	RT      string
}

func locateFromDlink(dl dlinkInfo) locateInput {
	return locateInput{FID: dl.FID, Path: dl.Path, ShareID: dl.ShareID, Vuk: dl.Vuk,
		Sign: dl.Sign, Dstime: dl.Dstime, R: dl.R, Expires: dl.Expires, RT: dl.RT}
}

// LocateDownload 对应 d.pcs.baidu.com/rest/2.0/pcs/file?method=locatedownload…。
// 客户端只用 BDUSS 走这一跳（不带 BDCLND），UA 是 P2SP 客户端 UA。
func (c *channel) LocateDownload(ctx context.Context, dl dlinkInfo) (locateResult, error) {
	return c.Locate(ctx, locateFromDlink(dl))
}

// Locate 用 locateInput 发 locatedownload 请求。
func (c *channel) Locate(ctx context.Context, in locateInput) (locateResult, error) {
	q := url.Values{}
	q.Set("ant", "1")
	q.Set("app_id", baiduID)
	q.Set("channel", clientChannel)
	q.Set("check_blue", "1")
	q.Set("chkbd", "0")
	q.Set("chkpc", "")
	q.Set("chkv", "1")
	q.Set("clienttype", "9")
	q.Set("deviceid", c.id.DeviceID)
	q.Set("devuid", c.id.DevUID)
	q.Set("dp-callid", "0")
	q.Set("dp-logid", strconv.FormatInt(9000000000000000000/1000+time.Now().UnixNano()%1000000000, 10))
	q.Set("dpkg", "1")
	q.Set("dsize", "0")
	q.Set("dstime", in.Dstime)
	q.Set("dtype", "1")
	q.Set("eck", "1")
	q.Set("ehps", "1")
	q.Set("err_ver", "1.0")
	q.Set("es", "1")
	q.Set("esl", "1")
	if in.Expires != "" {
		q.Set("expires", in.Expires)
	} else {
		q.Set("expires", "8h")
	}
	q.Set("fid", in.FID)
	q.Set("file_type", "0")
	q.Set("method", "locatedownload")
	q.Set("open_pflag", "0")
	q.Set("path", in.Path)
	q.Set("r", in.R)
	q.Set("rand", randHexBytes(20))
	q.Set("resvsflag", "1-7-1-1-1-1")
	if in.RT != "" {
		q.Set("rt", in.RT)
	} else {
		q.Set("rt", "sh")
	}
	q.Set("sd", "0")
	q.Set("shareid", in.ShareID)
	q.Set("sign", in.Sign)
	q.Set("stack_type", "1")
	if dstime, err := strconv.ParseInt(in.Dstime, 10, 64); err == nil {
		q.Set("time", strconv.FormatInt(dstime+8*3600, 10))
	}
	q.Set("ver", "4.0")
	q.Set("version", p2pVersion)
	q.Set("version_app", clientVersion)
	q.Set("vip", "2")
	q.Set("vuk", in.Vuk)

	u := pcsHost + "/rest/2.0/pcs/file?" + encodeForm(q)
	v, text, err := c.do(ctx, http.MethodPost, u, "", pcsUA, panHost+"/", bdussOnly(c.cookie))
	if err != nil {
		return locateResult{}, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	res := locateResult{Errno: jsonErrno(v), Raw: v}
	for _, key := range []string{"urls", "bakurls"} {
		list, _ := v[key].([]any)
		if len(list) == 0 {
			if s := asString(v[key]); s != "" {
				list = []any{s}
			}
		}
		var out []string
		for _, raw := range list {
			switch x := raw.(type) {
			case string:
				out = append(out, x)
			case map[string]any:
				out = append(out, asString(x["url"]))
			}
		}
		if key == "urls" {
			res.URLs = out
		} else {
			res.BakURLs = out
		}
	}
	res.EncryptKey = asString(v["encrypt_key"])
	res.Iv = asString(v["iv"])
	return res, nil
}

// bdussOnly 只保留 BDUSS：客户端跳 P2SP 时只带这一个 Cookie。
func bdussOnly(cookie string) string {
	for _, pair := range strings.Split(cookie, ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(pair), "BDUSS="); ok {
			return "BDUSS=" + v
		}
	}
	return ""
}

// encodeForm 按 application/x-www-form-urlencoded 转义（含空格 → %20，与百度客户端一致）。
func encodeForm(v url.Values) string {
	return strings.ReplaceAll(v.Encode(), "+", "%20")
}

func truncate(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if len(s) > 220 {
		return s[:220] + "…"
	}
	return s
}

// cookieNames 只回报 Cookie 名字（绝不返回值），用于确认 verify 是否把 BDCLND 带回来了。
func (c *channel) cookieNames() []string {
	var out []string
	for _, pair := range strings.Split(c.cookie, ";") {
		if name, _, ok := strings.Cut(strings.TrimSpace(pair), "="); ok && name != "" {
			out = append(out, name)
		}
	}
	return out
}

// bdstokenFromPage 抓分享页 HTML 里的 bdstoken（每个分享页动态生成）。
func (c *channel) bdstokenFromPage(ctx context.Context, shareURL string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, shareURL, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", clientUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	if c.cookie != "" {
		req.Header.Set("Cookie", c.cookie)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	c.mergeSetCookies(resp)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return ""
	}
	html := string(raw)
	for _, marker := range []string{"bdstoken: '", "bdstoken:'", "\"bdstoken\":\"", "\"bdstoken\": \""} {
		if i := strings.Index(html, marker); i >= 0 {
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
				return rest[:end]
			}
		}
	}
	return ""
}

// tplSign 取 tplconfig 的 sign/timestamp（浏览器形态：fields 带 jsToken）。
func (c *channel) tplSign(ctx context.Context, tplSurl, bdstoken string) (sign, ts string, errno int64, err error) {
	q := url.Values{}
	q.Set("surl", tplSurl)
	q.Set("fields", "sign,timestamp,jsToken")
	q.Set("view_mode", "1")
	q.Set("channel", "chunlei")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	if bdstoken != "" {
		q.Set("bdstoken", bdstoken)
	}
	v, text, err := c.do(ctx, http.MethodGet, panHost+"/share/tplconfig?"+encodeForm(q), "", clientUA, panHost+"/", c.cookie)
	if err != nil {
		return "", "", -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	perrno := jsonErrno(v)
	data, _ := v["data"].(map[string]any)
	if data == nil {
		data, _ = v["result"].(map[string]any)
	}
	return asString(data["sign"]), asString(data["timestamp"]), perrno, nil
}

// webSharedownload 走网页通道换链（浏览器形态参数），用于 A/B 对比：
// 若带上原生 verify 拿到的 BDCLND 后不再 -20，那就不必实现 locatedownload。
func (c *channel) webSharedownload(ctx context.Context, listSurl, uk, shareID, fid, path, bdstoken string, sign, ts string) (errno int64, msg string, err error) {
	return c.webSharedownloadVariant(ctx, listSurl, uk, shareID, fid, path, bdstoken, sign, ts, 1)
}

// webSharedownloadVariant 用不同 body 变体定位 errno=2 到底由哪个参数引起：
//
//	1=当前形态(extra+path_list)  2=不带 extra/sekey  3=加 type=nolimit
//	4=extra 用未解码的 BDCLND    5=fid_list 不转义
func (c *channel) webSharedownloadVariant(ctx context.Context, listSurl, uk, shareID, fid, path, bdstoken, sign, ts string, variant int) (errno int64, msg string, err error) {
	var sekey string
	for _, pair := range strings.Split(c.cookie, ";") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(pair), "BDCLND="); ok {
			if dec, derr := url.QueryUnescape(v); derr == nil {
				sekey = dec
			} else {
				sekey = v
			}
		}
	}
	q := url.Values{}
	q.Set("channel", "chunlei")
	q.Set("clienttype", "0")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	q.Set("sign", sign)
	q.Set("timestamp", ts)
	if bdstoken != "" {
		q.Set("bdstoken", bdstoken)
	}
	body := "encrypt=1"
	if variant == 3 {
		body += "&type=nolimit"
	}
	body += "&product=share&timestamp=" + url.QueryEscape(ts) +
		"&uk=" + url.QueryEscape(uk) +
		"&primaryid=" + url.QueryEscape(shareID) +
		"&fid_list=%5B" + url.QueryEscape(fid) + "%5D"
	if path != "" && variant != 6 {
		pl := path
		if variant == 7 {
			// 浏览器 HAR 里 path_list 是 [".zip"]（不是完整分享路径）：验证 fid 决定一切。
			if i := strings.LastIndex(path, "."); i >= 0 {
				pl = path[i:]
			}
		}
		body += "&path_list=" + url.QueryEscape("[\""+pl+"\"]")
	}
	if sekey != "" && variant != 2 {
		use := sekey
		if variant == 4 {
			for _, pair := range strings.Split(c.cookie, ";") {
				if v, ok := strings.CutPrefix(strings.TrimSpace(pair), "BDCLND="); ok {
					use = v // 不解码，直接用 Cookie 里的原值
				}
			}
		}
		extra, _ := json.Marshal(map[string]string{"sekey": use})
		body += "&extra=" + url.QueryEscape(string(extra))
	}
	if variant == 5 {
		body = strings.ReplaceAll(body, "%5B", "[")
		body = strings.ReplaceAll(body, "%5D", "]")
	}
	v, text, err := c.do(ctx, http.MethodPost, panHost+"/api/sharedownload?"+encodeForm(q), body, clientUA, panHost+"/s/"+listSurl, c.cookie)
	if err != nil {
		return -1, truncate(text), err
	}
	e := jsonErrno(v)
	if e == 0 {
		if _, enc := v["list"].(string); enc {
			return 0, "errno=0 且返回加密 list（成功换链）", nil
		}
		return 0, "errno=0（成功换链）", nil
	}
	return e, asString(v["show_msg"]), err
}

// shareDLink 试"车道 B"：分享域直接取链，免转存。
//
// 客户端证据（libbrowserengine.dylib）：
//
//	encrypt=0&product=sf&ct=pcygj&cv=%s&uk=%lld&primaryid=%lld&path_list=%s&type=dlink
//
// 端点形态未知，故按变体逐一试：
//
//	1 POST /api/sharedownload?type=dlink…   2 POST /api/sharedownload（type 只在 body）
//	3 GET  /api/sharedownload?<全部 query>  4 POST /share/download?type=dlink…
//	5 POST /api/sharedownload（不带 type，server 自己判）
func (c *channel) shareDLink(ctx context.Context, listSurl, uk, shareID, pathList, cv string, variant int) (errno int64, msg, firstHost string, body string, err error) {
	appVer := cv
	if appVer == "" {
		appVer = "8.10.3"
	}
	bodyForm := "encrypt=0&product=sf&ct=pcygj&cv=" + url.QueryEscape(appVer) +
		"&uk=" + url.QueryEscape(uk) +
		"&primaryid=" + url.QueryEscape(shareID) +
		"&path_list=" + url.QueryEscape(pathList)
	if variant != 5 {
		bodyForm += "&type=dlink"
	}

	q := url.Values{}
	q.Set("channel", "chunlei")
	q.Set("clienttype", "0")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	referer := panHost + "/s/" + listSurl

	switch variant {
	case 1:
		q.Set("type", "dlink")
		return c.dlinkCall(ctx, http.MethodPost, panHost+"/api/sharedownload?"+encodeForm(q), bodyForm, referer)
	case 2:
		return c.dlinkCall(ctx, http.MethodPost, panHost+"/api/sharedownload?"+encodeForm(q), bodyForm, referer)
	case 3:
		for _, kv := range strings.Split(bodyForm, "&") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				if dec, derr := url.QueryUnescape(v); derr == nil {
					q.Set(k, dec)
				} else {
					q.Set(k, v)
				}
			}
		}
		return c.dlinkCall(ctx, http.MethodGet, panHost+"/api/sharedownload?"+encodeForm(q), "", referer)
	case 4:
		q.Set("type", "dlink")
		return c.dlinkCall(ctx, http.MethodPost, panHost+"/share/download?"+encodeForm(q), bodyForm, referer)
	default:
		return c.dlinkCall(ctx, http.MethodPost, panHost+"/api/sharedownload?"+encodeForm(q), bodyForm, referer)
	}
}

func (c *channel) dlinkCall(ctx context.Context, method, rawURL, body, referer string) (int64, string, string, string, error) {
	v, text, err := c.do(ctx, method, rawURL, body, clientUA, referer, c.cookie)
	if err != nil && v == nil {
		return -1, truncate(text), "", truncate(text), err
	}
	msg := asString(v["show_msg"])
	if msg == "" {
		msg = asString(v["error_msg"])
		msg = asString(v["err_msg"])
	}
	// 找响应里第一个 http 链接，只回报主机名（不打印直链）。
	host := firstURLHost(v)
	return jsonErrno(v), msg, host, truncate(text), nil
}

// firstURLHost 深度遍历响应，返回第一个 http(s) URL 的主机名与参数个数。
func firstURLHost(v any) string {
	switch x := v.(type) {
	case map[string]any:
		for _, val := range x {
			if h := firstURLHost(val); h != "" {
				return h
			}
		}
	case []any:
		for _, val := range x {
			if h := firstURLHost(val); h != "" {
				return h
			}
		}
	case string:
		if strings.HasPrefix(x, "http://") || strings.HasPrefix(x, "https://") {
			if u, err := url.Parse(x); err == nil && u.Host != "" {
				return u.Host
			}
		}
	}
	return ""
}

// shortURLInfo 对应 POST /api/shorturlinfo?root=1（客户端车道 A/B 的第 1 步），
// 返回 shareid 与 uk —— 后续 sharedownload/type=dlink 都必须带对 uk。
func (c *channel) shortURLInfo(ctx context.Context, listSurl string) (shareID, uk string, errno int64, err error) {
	q := c.clientParams("8", url.Values{"surl": {listSurl}, "root": {"1"}})
	v, text, err := c.do(ctx, http.MethodPost, panHost+"/api/shorturlinfo?"+encodeForm(q), "", clientUA, panHost+"/", c.cookie)
	if err != nil {
		return "", "", -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	return asString(v["shareid"]), asString(v["uk"]), jsonErrno(v), nil
}

// webShareMeta 用网页形态的 share/list（clienttype=0）取 share_id/uk。
// 原生 clienttype=8 的列表只返回 uk、不返回 shareid，而 sharedownload/type=dlink
// 的 primaryid 必须是 shareid，所以这里补一次网页列表。
func (c *channel) webShareMeta(ctx context.Context, listSurl string) (shareID, uk string, errno int64, err error) {
	q := url.Values{}
	q.Set("channel", "chunlei")
	q.Set("clienttype", "0")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	q.Set("shorturl", listSurl)
	q.Set("root", "1")
	q.Set("desc", "1")
	q.Set("showempty", "0")
	q.Set("order", "time")
	q.Set("view_mode", "1")
	q.Set("page", "1")
	q.Set("num", "1")
	v, text, err := c.do(ctx, http.MethodGet, panHost+"/share/list?"+encodeForm(q), "", clientUA, panHost+"/s/"+listSurl, c.cookie)
	if err != nil {
		return "", "", -1, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	return asString(v["share_id"]), asString(v["uk"]), jsonErrno(v), nil
}

// verifyPwdWeb 是浏览器形态的提取码验证（clienttype=0），与 quickget 生产代码
// verifySharePwd 同形：POST /share/verify?t=<ms>&surl=<listSurl>&channel=chunlei
// &web=1&app_id=250528[&bdstoken]&clienttype=0，body pwd=..&vcode=&vcode_str=
func (c *channel) verifyPwdWeb(ctx context.Context, listSurl, pwd, bdstoken string) (int64, bool, error) {
	q := url.Values{}
	q.Set("t", strconv.FormatInt(time.Now().UnixMilli(), 10))
	q.Set("surl", listSurl)
	q.Set("channel", "chunlei")
	q.Set("web", "1")
	q.Set("app_id", baiduID)
	q.Set("clienttype", "0")
	if bdstoken != "" {
		q.Set("bdstoken", bdstoken)
	}
	body := "pwd=" + url.QueryEscape(pwd) + "&vcode=&vcode_str="
	v, text, err := c.do(ctx, http.MethodPost, panHost+"/share/verify?"+encodeForm(q), body, clientUA, panHost+"/s/"+listSurl, c.cookie)
	if err != nil {
		return -1, false, fmt.Errorf("%w（%s）", err, truncate(text))
	}
	randsk := asString(v["randsk"])
	return jsonErrno(v), randsk != "", nil
}

// jsonErrnoKey 读任意 errno 风格的键（PCS 接口用 error_code 而不是 errno）。
func jsonErrnoKey(v map[string]any, key string) int64 {
	if n, ok := v[key].(json.Number); ok {
		i, _ := n.Int64()
		return i
	}
	return -1
}

// baiduPCSUA 是 AGENTS.md 里直链下载用的安卓客户端 UA（与 P2SP UA 不同族）。
const baiduPCSUA = "netdisk;P2SP;3.0.0.8;netdisk;11.12.3;ANG-AN00;android-android;10.0;JSbridge4.4.0;jointBridge;1.1.0;"

// firstJSONError 从 CDN 的 JSON 错误体里摘出可读信息（不打印直链/签名）。
func firstJSONError(body string) string {
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(body)))
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return truncate(body)
	}
	for _, k := range []string{"error_msg", "error_code", "errno", "msg", "show_msg"} {
		if x := asString(v[k]); x != "" {
			return k + "=" + x
		}
	}
	return truncate(body)
}
