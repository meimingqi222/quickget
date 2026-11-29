// Package quark 实现夸克网盘（pan.quark.cn）的独立网盘插件。
//
// 协议链路：
//  1. POST drive-h.quark.cn/1/clouddrive/share/sharepage/token -> 用 pwd_id + passcode 换取 stoken（免登录）；
//  2. GET  drive-h.quark.cn/1/clouddrive/share/sharepage/detail -> 8 并发 BFS 递归分页枚举目录树（免登录）；
//  3. POST drive-h.quark.cn/1/clouddrive/share/sharepage/save + GET drive-pc.quark.cn/1/clouddrive/task
//     -> 按 pdir_fid 分组、每批 <=20 个转存到个人网盘 /QuickGet_tmp 临时目录（需登录 Cookie）；
//  4. POST drive-pc.quark.cn/1/clouddrive/file/download?pr=ucpro&fr=pc
//     -> 携带官方 PC 客户端 UA（quark-cloud-drive/...）换取真实 download_url，绕过网页端 >1GB 强制拉起客户端限制，
//     并捕获响应 Set-Cookie 中刷新的 __puus 写入 ResolvedFile.DownloadCookies；
//  5. 下载完成后自动调用 POST drive-pc.quark.cn/1/clouddrive/file/delete 清理临时转存副本。
package quark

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

const (
	// PCClientUA 模拟夸克官方 PC 客户端，允许 /file/download 直接签发 >1GB 大文件直链。
	PCClientUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/3.14.2 Chrome/112.0.5615.165 Electron/24.1.3.8 Safari/537.36 Channel/pckk_other_ch"
	// Referer / Origin 为夸克网盘 API 与下载 CDN 校验的来源头。
	Referer = "https://pan.quark.cn/"
	Origin  = "https://pan.quark.cn"

	tempDirName = "QuickGet_tmp"
)

// 以下端点地址为包级变量，默认指向官方线上域名，仅供单元测试替换为 httptest.Server。
var (
	driveHBase      = "https://drive-h.quark.cn"
	drivePCBase     = "https://drive-pc.quark.cn"
	driveMemberBase = "https://drive-member-h.quark.cn"
)

func init() {
	core.RegisterProvider(Quark{})
	core.RegisterDirectURLRule("quark", func(rawURL string) (string, uint64, bool) {
		if IsDirectDownloadURL(rawURL) {
			return PCClientUA, 0, true
		}
		return "", 0, false
	})
}

// Quark 实现 QuickGet 的完整流式网盘插件接口。
type Quark struct{}

func (Quark) ID() string            { return "quark" }
func (Quark) DisplayName() string   { return "夸克网盘" }
func (Quark) Matches(u string) bool { return IsShareURL(u) }
func (Quark) DownloadUA() string    { return PCClientUA }
func (Quark) MaxPartSize() uint64   { return 0 }

func (Quark) CheckLogin(cookies, ua string) (core.AccountInfo, error) {
	return CheckLogin(cookies, ua)
}

func (Quark) Resolve(req core.NetdiskRequest, cookies, ua string) ([]core.ResolvedFile, error) {
	return ResolveShare(req, cookies, ua)
}

func (Quark) Enumerate(ctx context.Context, req core.NetdiskRequest, cookies, ua string, onProgress func(core.EnumProgress)) (*core.ShareEnumResult, error) {
	return EnumerateShare(ctx, req, cookies, ua, onProgress)
}

func (Quark) ResolveBatch(ctx context.Context, sess *core.ShareEnumResult, items []core.ShareEnumItem, ua string) ([]core.ResolvedFile, error) {
	return ResolveBatch(ctx, sess, items, ua)
}

func (Quark) ProbeRoot(ctx context.Context, req core.NetdiskRequest, cookies, ua string) (*core.ShareEnumResult, error) {
	return ProbeShareRoot(ctx, req, cookies, ua)
}

func (Quark) StreamEnumerate(ctx context.Context, sess *core.ShareEnumResult, req core.NetdiskRequest, ua string, onBatch func([]core.ShareEnumItem), onProgress func(core.EnumProgress)) error {
	return StreamEnumerate(ctx, sess, req, ua, onBatch, onProgress)
}

func (Quark) PrepareSession(ctx context.Context, req core.NetdiskRequest, cookies, ua string, meta map[string]string) (*core.ShareEnumResult, error) {
	return PrepareSession(ctx, req, cookies, ua, meta)
}

func (Quark) DownloadOptions(file core.ResolvedFile, rawCookies, shareURL, defaultUA string) core.HTTPDownloadOptions {
	var dlCookies string
	if file.NeedsCookies && CredentialURL(file.Dlink) {
		if strings.TrimSpace(file.DownloadCookies) != "" {
			dlCookies = strings.TrimSpace(file.DownloadCookies)
		} else {
			dlCookies = SelectCookies(rawCookies)
		}
	}
	return core.HTTPDownloadOptions{
		UA:      PCClientUA,
		Cookies: dlCookies,
		Referer: Referer,
	}
}

func (Quark) CleanupTransfers(ctx context.Context, cookies string, paths []string) error {
	return DeleteFiles(ctx, cookies, paths)
}

var (
	_ core.ShareStreamProvider  = Quark{}
	_ core.ShareDownloadPolicy  = Quark{}
	_ core.ShareTransferCleaner = Quark{}
)

// IsShareURL 判断链接是否是夸克网盘分享页（pan.quark.cn/s/<pwd_id>）。
func IsShareURL(raw string) bool {
	_, _, _, err := ParseShareURL(raw)
	return err == nil
}

// ParseShareURL 从夸克分享链接提取 pwd_id、可选提取码（?pwd=xxxx）以及可选 hash 子目录 pdir_fid。
// 示例：https://pan.quark.cn/s/AbcDef123456?pwd=xxxx#/list/share/dirfid123-foldername
func ParseShareURL(raw string) (pwdID, passcode, startDirFID string, err error) {
	u, perr := url.Parse(strings.TrimSpace(raw))
	if perr != nil {
		return "", "", "", fmt.Errorf("不是夸克网盘分享链接：%s", raw)
	}
	host := strings.ToLower(u.Hostname())
	if host != "pan.quark.cn" && host != "pan.quark.com" {
		return "", "", "", fmt.Errorf("不是夸克网盘分享链接：%s", raw)
	}
	pathSegs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(pathSegs) < 2 || pathSegs[0] != "s" || strings.TrimSpace(pathSegs[1]) == "" {
		return "", "", "", fmt.Errorf("夸克网盘分享链接缺少分享 ID：%s", raw)
	}
	pwdID = strings.TrimSpace(pathSegs[1])
	passcode = strings.TrimSpace(u.Query().Get("pwd"))

	// 解析 hash 中的子目录节点：#/list/share/<fid>-<name> 或 #/list/share/<fid1>-<n1>/<fid2>-<n2>
	frag := strings.TrimPrefix(strings.TrimSpace(u.Fragment), "/")
	if strings.HasPrefix(frag, "list/share/") {
		rest := strings.Trim(strings.TrimPrefix(frag, "list/share/"), "/")
		if rest != "" {
			parts := strings.Split(rest, "/")
			last := parts[len(parts)-1]
			if dash := strings.IndexByte(last, '-'); dash > 0 {
				last = last[:dash]
			}
			if last != "" && last != "0" {
				startDirFID = last
			}
		}
	}
	return pwdID, passcode, startDirFID, nil
}

// IsDirectDownloadURL 识别夸克下载 CDN 域，供粘贴直链时自动套用 PC 客户端 UA。
func IsDirectDownloadURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return strings.HasSuffix(host, ".quark.cn") && (strings.HasPrefix(host, "dl-") || strings.Contains(host, "dl.") || strings.Contains(host, "pds"))
}

// CredentialURL 判断下载直链的主机是否允许接收夸克登录/临时鉴权 Cookie（严防 Cookie 泄露到无关域名）。
func CredentialURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, suffix := range []string{"quark.cn", "quark.com", "uc.cn", "alibabausercontent.com", "alicdn.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	// 允许本地环回地址供单元测试验证 Cookie 透传。
	return host == "127.0.0.1" || host == "localhost"
}

// SelectCookies 清洗并去重夸克 Cookie 字符串（过滤非法控制字符，保留夸克鉴权所需字段）。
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

// MergeSetCookies 将响应 Set-Cookie（如 /file/download 刷新的 __puus）合并覆盖进现有 Cookie 字符串。
func MergeSetCookies(base string, setCookies []*http.Cookie) string {
	if len(setCookies) == 0 {
		return SelectCookies(base)
	}
	var order []string
	vals := make(map[string]string)
	addPair := func(k, v string) {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || !core.ValidHeaderValue(k) || !core.ValidHeaderValue(v) {
			return
		}
		if _, exists := vals[k]; !exists {
			order = append(order, k)
		}
		vals[k] = v
	}
	for _, part := range strings.Split(base, ";") {
		if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok {
			addPair(k, v)
		}
	}
	for _, c := range setCookies {
		if c == nil || c.Name == "" {
			continue
		}
		addPair(c.Name, c.Value)
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, k+"="+vals[k])
	}
	return strings.Join(parts, "; ")
}

// HasAuthCookie 检查是否带有夸克登录态 Cookie（__pus / __puus / __kps / __uid）。
func HasAuthCookie(cookies string) bool {
	for _, part := range strings.Split(cookies, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		switch strings.TrimSpace(k) {
		case "__pus", "__puus", "__kps", "__uid":
			return true
		}
	}
	return false
}

// CheckLogin 探测夸克账号登录状态与会员限速档位。
func CheckLogin(rawCookies, ua string) (core.AccountInfo, error) {
	cookies := SelectCookies(rawCookies)
	if !HasAuthCookie(cookies) {
		return core.AccountInfo{LoggedIn: false, Speed: core.SpeedThrottled}, nil
	}
	if ua == "" {
		ua = PCClientUA
	}
	client, err := core.NewHTTPClient(ua, "")
	if err != nil {
		return core.AccountInfo{}, err
	}
	u := driveMemberBase + "/1/clouddrive/member?pr=ucpro&fr=pc&fetch_subscribe=true&fetch_identity=true"
	resp, err := client.Do(core.Request{
		URL:     u,
		Header:  quarkHeaders(cookies),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return core.AccountInfo{}, err
	}
	text, err := resp.Text()
	if err != nil {
		return core.AccountInfo{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return core.AccountInfo{LoggedIn: false, Speed: core.SpeedThrottled}, nil
	}
	return ParseMemberInfo(text), nil
}

// ParseMemberInfo 解析 /1/clouddrive/member 响应映射账号权益档位。
func ParseMemberInfo(raw string) core.AccountInfo {
	var body struct {
		Status int `json:"status"`
		Code   int `json:"code"`
		Data   struct {
			MemberType string `json:"member_type"`
		} `json:"data"`
	}
	if json.Unmarshal([]byte(raw), &body) != nil {
		return core.AccountInfo{Speed: core.SpeedUnknown}
	}
	if body.Code != 0 && body.Status != 200 {
		return core.AccountInfo{LoggedIn: false, Speed: core.SpeedThrottled}
	}
	mt := strings.ToUpper(strings.TrimSpace(body.Data.MemberType))
	switch mt {
	case "SUPER_VIP", "Z_VIP", "EXP_SVIP":
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedFull, Label: "SVIP"}
	case "VIP", "MINI_VIP":
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedBoosted, Label: "VIP"}
	case "NORMAL":
		return core.AccountInfo{LoggedIn: true, Speed: core.SpeedThrottled, Label: "普通"}
	default:
		if mt != "" {
			return core.AccountInfo{LoggedIn: true, Speed: core.SpeedUnknown, Label: mt}
		}
		return core.AccountInfo{LoggedIn: false, Speed: core.SpeedThrottled}
	}
}

// DeleteFiles 批量删除用户夸克网盘中的临时转存文件（按 fid 列表）。
func DeleteFiles(ctx context.Context, rawCookies string, fids []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var cleaned []string
	seen := make(map[string]bool, len(fids))
	for _, id := range fids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		cleaned = append(cleaned, id)
	}
	if len(cleaned) == 0 {
		return nil
	}
	cookies := SelectCookies(rawCookies)
	if !HasAuthCookie(cookies) {
		return errors.New("缺少夸克登录 Cookie，无法清理临时文件")
	}
	client, err := core.NewHTTPClient(PCClientUA, "")
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"action_type":  2,
		"filelist":     cleaned,
		"exclude_fids": []string{},
	})
	if err != nil {
		return err
	}
	u := drivePCBase + "/1/clouddrive/file/delete?pr=ucpro&fr=pc"
	hdr := quarkHeaders(cookies)
	hdr.Set("Content-Type", "application/json;charset=UTF-8")
	resp, err := client.Do(core.Request{
		Ctx:     ctx,
		Method:  http.MethodPost,
		URL:     u,
		Header:  hdr,
		Body:    string(payload),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return err
	}
	text, err := resp.Text()
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("夸克删除临时文件 HTTP %d：%s", resp.StatusCode, core.TruncateHead(text, 200))
	}
	var res quarkEnvelope
	if json.Unmarshal([]byte(text), &res) == nil && res.Code != 0 {
		return fmt.Errorf("夸克删除临时文件失败（code=%d）：%s", res.Code, res.Message)
	}
	core.Logf("夸克清理 %d 个临时转存文件完成", len(cleaned))
	return nil
}

func quarkHeaders(cookies string) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json, text/plain, */*")
	h.Set("Referer", Referer)
	h.Set("Origin", Origin)
	if cookies != "" {
		h.Set("Cookie", cookies)
	}
	return h
}

type quarkEnvelope struct {
	Status  int             `json:"status"`
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}
