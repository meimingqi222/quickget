// Package pan115 实现 115 网盘（115.com / 115cdn.com）插件，支持两种模式：
//
// 模式 A —— 分享链接（主要）：
//   用户粘贴 https://115.com/s/<code>?password=<pwd> 或 https://115cdn.com/s/<code>?password=<pwd>。
//   1. GET 115cdn.com/webapi/share/snap 分页 + BFS 递归枚举目录树（fid=文件，cid=子目录）；
//   2. GET 115cdn.com/webapi/share/downurl 按 file_id 换 CDN 直链（data.url.url 嵌套对象）。
//
// 模式 B —— 个人网盘目录（次要）：
//   用户粘贴自己网盘的 https://115.com/?cid=<cid> 或 /storage/allfiles?cid=<cid>。
//   1. GET webapi.115.com/files 分页枚举；
//   2. GET webapi.115.com/files/download?pickcode=xx 得 file_url_302，
//      再 GET 该中转 URL（返回 JSON 而非重定向）取 file_url 作为最终直链。
//
// 两种模式均实现 core.ShareStreamProvider（ProbeRoot/StreamEnumerate/PrepareSession），
// 因此桌面端与 quickgetd 自动获得边扫边下、断点续传与滑动窗口换链能力。
// 115 为自有网盘/直链签名方式，不涉及转存，故不实现 ShareTransferCleaner。
package pan115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

// BrowserUA 模拟桌面 Chrome，webapi 与 CDN 均按浏览器流量校验。
const BrowserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// 端点地址为包级变量，默认指向官方线上域名，仅供单元测试替换为 httptest.Server。
var (
	webapiBase = "https://webapi.115.com"
	shareBase  = "https://115cdn.com"
)

func init() {
	core.RegisterProvider(Pan115{})
	core.RegisterDirectURLRule("pan115", func(rawURL string) (string, uint64, bool) {
		if IsDirectDownloadURL(rawURL) {
			return BrowserUA, 0, true
		}
		return "", 0, false
	})
}

// Pan115 实现 QuickGet 的完整流式网盘插件接口。
type Pan115 struct{}

func (Pan115) ID() string          { return "115" }
func (Pan115) DisplayName() string { return "115网盘" }
func (Pan115) Matches(u string) bool {
	if _, _, err := ParseShareLink(u); err == nil {
		return true
	}
	_, err := ParseDriveURL(u)
	return err == nil
}
func (Pan115) DownloadUA() string  { return BrowserUA }
func (Pan115) MaxPartSize() uint64 { return 0 }

func (Pan115) CheckLogin(cookies, ua string) (core.AccountInfo, error) {
	return CheckLogin(cookies, ua)
}

func (Pan115) Resolve(req core.NetdiskRequest, cookies, ua string) ([]core.ResolvedFile, error) {
	return ResolveShare(req, cookies, ua)
}

func (Pan115) Enumerate(ctx context.Context, req core.NetdiskRequest, cookies, ua string, onProgress func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	return EnumerateShare(ctx, req, cookies, ua, onProgress)
}

func (Pan115) ResolveBatch(ctx context.Context, sess *core.ShareEnumResult, items []core.ShareEnumItem, ua string) ([]core.ResolvedFile, error) {
	return ResolveBatch(ctx, sess, items, ua)
}

func (Pan115) ProbeRoot(ctx context.Context, req core.NetdiskRequest, cookies, ua string) (*core.ShareEnumResult, error) {
	return ProbeShareRoot(ctx, req, cookies, ua)
}

func (Pan115) StreamEnumerate(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error {
	return StreamEnumerate(ctx, sess, req, ua, onBatch, onProgress)
}

func (Pan115) PrepareSession(ctx context.Context, req core.NetdiskRequest, cookies, ua string, meta map[string]string) (*core.ShareEnumResult, error) {
	return PrepareSession(ctx, req, cookies, ua, meta)
}

// DownloadOptions 仅在直链主机属于 115 CDN/官方域时携带过滤后的 Cookie，严防泄露。
func (Pan115) DownloadOptions(file core.ResolvedFile, rawCookies, shareURL, defaultUA string) core.HTTPDownloadOptions {
	var dlCookies string
	if file.NeedsCookies && CredentialURL(file.Dlink) {
		if strings.TrimSpace(file.DownloadCookies) != "" {
			dlCookies = strings.TrimSpace(file.DownloadCookies)
		} else {
			dlCookies = SelectCookies(rawCookies)
		}
	}
	return core.HTTPDownloadOptions{
		UA:      BrowserUA,
		Cookies: dlCookies,
		Referer: shareURL,
	}
}

var (
	_ core.ShareStreamProvider = Pan115{}
	_ core.ShareDownloadPolicy = Pan115{}
)

// ---------- URL 解析 ----------

func is115Host(host string) bool {
	switch strings.ToLower(host) {
	case "115.com", "www.115.com", "115cdn.com", "www.115cdn.com":
		return true
	}
	return false
}

// ParseShareLink 解析 115 分享链接，提取 share_code 与可选提取码（?password= 或 ?pwd=）。
// 例：https://115.com/s/swabcd12345?password=abcd 或 https://115cdn.com/s/swabcd12345
func ParseShareLink(raw string) (shareCode, receiveCode string, err error) {
	u, perr := url.Parse(strings.TrimSpace(raw))
	if perr != nil || !is115Host(u.Hostname()) {
		return "", "", fmt.Errorf("不是 115 网盘链接：%s", raw)
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) < 2 || segs[0] != "s" || strings.TrimSpace(segs[1]) == "" {
		return "", "", fmt.Errorf("不是 115 分享链接：%s", raw)
	}
	shareCode = strings.TrimSpace(segs[1])
	for _, c := range shareCode {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return "", "", fmt.Errorf("115 分享码无效：%s", raw)
		}
	}
	receiveCode = strings.TrimSpace(u.Query().Get("password"))
	if receiveCode == "" {
		receiveCode = strings.TrimSpace(u.Query().Get("pwd"))
	}
	return shareCode, receiveCode, nil
}

// ParseDriveURL 解析 115 个人网盘目录链接，提取 cid（缺省/0 视为根目录）。
// 仅匹配带 cid 查询参数或 /storage/allfiles 路径的 115.com 链接。
func ParseDriveURL(raw string) (cid string, err error) {
	u, perr := url.Parse(strings.TrimSpace(raw))
	if perr != nil {
		return "", fmt.Errorf("不是 115 网盘链接：%s", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host != "115.com" && host != "www.115.com" {
		return "", fmt.Errorf("不是 115 个人网盘链接：%s", raw)
	}
	if strings.HasPrefix(strings.Trim(u.Path, "/"), "s/") || u.Path == "/s" {
		return "", fmt.Errorf("115 分享链接请直接使用 /s/ 地址：%s", raw)
	}
	cid = strings.TrimSpace(u.Query().Get("cid"))
	isStorage := strings.HasPrefix(u.Path, "/storage/allfiles")
	if cid == "" && !isStorage {
		return "", fmt.Errorf("115 链接缺少 cid 参数：%s", raw)
	}
	if cid == "" {
		cid = "0"
	}
	for _, c := range cid {
		if c < '0' || c > '9' {
			return "", fmt.Errorf("115 目录 cid 无效：%s", raw)
		}
	}
	return cid, nil
}

// IsDirectDownloadURL 识别 115 下载 CDN 域，供粘贴直链时自动套用浏览器 UA。
func IsDirectDownloadURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "115cdn.net" || strings.HasSuffix(host, ".115cdn.net")
}

// CredentialURL 判断下载直链主机是否允许接收 115 登录 Cookie（严防泄露到无关域名）。
func CredentialURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, suffix := range []string{"115cdn.net", "115.com", "115cdn.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	// 允许本地环回地址供单元测试验证 Cookie 透传。
	return host == "127.0.0.1" || host == "localhost"
}

// SelectCookies 清洗并去重 115 Cookie 字符串（过滤非法控制字符）。
func SelectCookies(raw string) string {
	var order []string
	vals := make(map[string]string)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || !core.ValidHeaderValue(k) || !core.ValidHeaderValue(v) {
			continue
		}
		if _, exists := vals[k]; !exists {
			order = append(order, k)
		}
		vals[k] = v
	}
	if len(order) == 0 {
		return ""
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, k+"="+vals[k])
	}
	return strings.Join(parts, "; ")
}

// HasAuthCookie 检查是否带有 115 登录态 Cookie（UID+CID+SEID 三件套）。
func HasAuthCookie(cookies string) bool {
	need := map[string]bool{"UID": false, "CID": false, "SEID": false}
	for _, part := range strings.Split(cookies, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		k = strings.TrimSpace(k)
		if _, tracked := need[k]; tracked {
			need[k] = true
		}
	}
	return need["UID"] && need["CID"] && need["SEID"]
}

// CheckLogin 探测 115 账号登录状态与会员限速档位。
func CheckLogin(rawCookies, ua string) (core.AccountInfo, error) {
	cookies := SelectCookies(rawCookies)
	if !HasAuthCookie(cookies) {
		return core.AccountInfo{LoggedIn: false, Speed: core.SpeedThrottled}, nil
	}
	if ua == "" {
		ua = BrowserUA
	}
	client, err := core.NewHTTPClient(ua, "")
	if err != nil {
		return core.AccountInfo{}, err
	}
	hdr := http.Header{}
	hdr.Set("Accept", "application/json, text/plain, */*")
	hdr.Set("Referer", "https://115.com/")
	hdr.Set("Cookie", cookies)

	resp, err := client.Do(core.Request{
		URL:     webapiBase + "/user/space_detail",
		Header:  hdr,
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return core.AccountInfo{}, err
	}
	text, err := resp.Text()
	if err != nil {
		return core.AccountInfo{}, err
	}
	var space struct {
		State bool `json:"state"`
	}
	if json.Unmarshal([]byte(text), &space) != nil || !space.State {
		return core.AccountInfo{LoggedIn: false, Speed: core.SpeedThrottled}, nil
	}

	// 已登录，再探会员档位。
	vipResp, err := client.Do(core.Request{
		URL:     webapiBase + "/user/vip_limit?feature=2",
		Header:  hdr,
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedUnknown}, nil
	}
	vipText, err := vipResp.Text()
	if err != nil {
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedUnknown}, nil
	}
	return ParseVIPInfo(vipText), nil
}

// ParseVIPInfo 解析 /user/vip_limit 响应映射会员档位。
func ParseVIPInfo(raw string) core.AccountInfo {
	var body struct {
		State bool `json:"state"`
		Data  struct {
			UserLimit struct {
				Level     string `json:"level"`
				LevelName string `json:"level_name"`
			} `json:"user_limit"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &body) != nil || !body.State {
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedUnknown}
	}
	level := strings.TrimSpace(body.Data.UserLimit.Level)
	name := strings.TrimSpace(body.Data.UserLimit.LevelName)
	switch level {
	case "0":
		if name == "" {
			name = "免费"
		}
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedThrottled, Label: name}
	case "":
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedUnknown}
	default:
		// level >= 1 视为付费会员满速。
		if name == "" {
			name = "VIP"
		}
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedFull, Label: name}
	}
}

var errNotLoggedIn = errors.New("下载 115 个人网盘文件需要先在浏览器登录 115.com")
