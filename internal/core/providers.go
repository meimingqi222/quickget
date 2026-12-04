package core

// 网盘分享解析的插件式抽象层。
//
// 各家网盘的分享直链协议差异很大，但对外能力是同构的：
//  1. 认领链接：这个 URL 归不归我管；
//  2. 探测登录档位：决定直链的服务器限速水平，给用户可见的加速反馈；
//  3. 解析：分享链接 + 浏览器 Cookie → 一批带签名的明文直链。
//
// 上层（收件箱、界面、HTTP 引擎）只依赖这里的接口与结构体。新增一家网盘：实现
// ShareProvider，往 providers 表里加一行即可。

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"unicode/utf8"
)

// TruncateHead 按字符数截断过长文本（供日志与错误摘要使用）。
func TruncateHead(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// NetdiskRequest 是收件箱里的网盘任务请求。Provider 留空时按 ShareURL 自动认领。
type NetdiskRequest struct {
	// Provider 是提供商 id（如 "baidu"）。空 = 自动识别。
	Provider string `json:"provider,omitempty"`
	// ShareURL 是分享页 URL，也是解析请求的 Referer。
	ShareURL string `json:"share_url"`
	// Fids 只下载这些文件 id。空 = 全部普通文件（含递归目录）。id 的形态由各家自定义。
	Fids []string `json:"fids"`
	// Sekey 是提取码/访问凭证覆盖；一般留空，由各家从 Cookie 自行提取。
	Sekey *string `json:"sekey"`
	// JSToken 是分享页 window.jsToken，供百度 sharedownload 使用。
	JSToken string `json:"js_token,omitempty"`
	// BaiduSignature 是浏览器在当前分享页取得的短期下载签名。
	BaiduSignature *BaiduShareSignature `json:"baidu_signature,omitempty"`
	// Dir 可选，指定从分享内的某个子目录开始枚举（如 "/示例资料/项目文档"）。
	Dir string `json:"dir,omitempty"`
	// Vcode/VcodeStr 是用户输入的图形验证码及配套串：当服务端返回 *CaptchaError
	// 挑战时，调用方展示图片、收集输入后随下一次请求回传。
	Vcode    string `json:"vcode,omitempty"`
	VcodeStr string `json:"vcode_str,omitempty"`
	// CaptchaKind 区分分享提取码验证与文件换链验证，避免把一次性验证码发给错误接口。
	CaptchaKind string `json:"captcha_kind,omitempty"`
}

type BaiduShareSignature struct {
	Sign      string `json:"sign"`
	Timestamp string `json:"timestamp"`
}

const (
	CaptchaKindShareVerify   = "share_verify"
	CaptchaKindShareDownload = "sharedownload"
	CaptchaStageScan         = "scan"
	CaptchaStageResolve      = "resolve"
)

// ShareCaptchaRefresher 为"点击刷新验证码"重新取码：百度每次取码都会废弃
// 上一个 vcode，返回的新 vcodeStr/imgURL 须由上层覆盖旧值后展示。
type ShareCaptchaRefresher interface {
	RefreshCaptcha(ctx context.Context, kind, shareURL, cookies, ua string) (vcodeStr, imgURL string, err error)
}

// CaptchaError 表示网盘服务端要求输入图形验证码（风控）。携带验证码材料供上层
// 展示图片；上层收集用户输入后把它塞进 NetdiskRequest.Vcode/VcodeStr 重试。
type CaptchaError struct {
	VcodeStr string // /api/getvcode 返回的 vcode 串（提交答案时作 vcode_str 原样回传）
	ImgURL   string // 验证码图片地址（genimage）
	Kind     string // share_verify 或 sharedownload
	Err      error  // 触发挑战的原始错误
}

func (e *CaptchaError) Error() string { return e.Err.Error() }
func (e *CaptchaError) Unwrap() error { return e.Err }

// MarshalJSON 把空 Fids 写成 []：Rust 版读取时不接受 null。
func (r NetdiskRequest) MarshalJSON() ([]byte, error) {
	type plain NetdiskRequest
	if r.Fids == nil {
		r.Fids = []string{}
	}
	return json.Marshal(plain(r))
}

// ResolvedFile 是解析产物：一个可直接下载的文件。
type ResolvedFile struct {
	Dlink    string
	Filename string
	Size     uint64
	// TransferPath 是转存到网盘的路径。下载完成后用于清理网盘临时文件；
	// 空 = 非转存方式获取的直链，无需清理。
	TransferPath string
	// FsID 是网盘侧文件唯一标识，用于按需刷新过期直链。
	FsID string
	// RelPath 是相对于分享根目录的安全相对路径（正斜杠分隔），用于保留多级子目录结构。
	// 空时调用方应回退到 Filename。
	RelPath string
	// NeedsCookies 表示 dlink 需要网盘会话 Cookie（如 d.pcs.baidu.com 分享直链）；
	// 转存后的 bkt 直链签名已含身份，不需要带 Cookie。
	NeedsCookies bool
	// DownloadCookies 可选：若换链接口通过 Set-Cookie 刷新了与直链绑定的临时鉴权 Cookie（如夸克 __puus），
	// 插件可在此传入供本次直链下载使用（仅存内存，不序列化）。
	DownloadCookies string `json:"-"`
	// ExpiresAt 是直链预计过期时间（Unix 秒，0 表示未知）。
	ExpiresAt int64
}

// EffectiveRelPath 返回用于落盘与展示的相对路径；未设置时退化为 Filename。
func (f ResolvedFile) EffectiveRelPath() string {
	if f.RelPath != "" {
		return f.RelPath
	}
	return f.Filename
}

// ShareEnumItem 是阶段一目录树枚举出的单个叶子文件元数据。
type ShareEnumItem struct {
	FsID       string `json:"fs_id"`
	Name       string `json:"name"`
	RelPath    string `json:"rel_path"`
	ServerPath string `json:"server_path,omitempty"`
	Size       uint64 `json:"size"`
	MD5        string `json:"md5,omitempty"`
	// Dlink 可选：若通过 context/islist=1 加速通道枚举，服务端会顺带返回直链，
	// 在有效期内可直接复用，无需二次请求 sharedownload。
	Dlink     string `json:"-"`
	ExpiresAt int64  `json:"-"`
}

// ShareEnumResult 是阶段一目录树枚举的通用结果，同时通过 Extra/State 保存插件会话信息以供按需换链。
type ShareEnumResult struct {
	Provider   string          `json:"provider"`
	ShareURL   string          `json:"share_url"`
	RootName   string          `json:"root_name"`
	ShareID    string          `json:"share_id,omitempty"`
	UK         string          `json:"uk,omitempty"`
	TotalSize  uint64          `json:"total_size"`
	Files      []ShareEnumItem `json:"files"`
	SingleFile bool            `json:"-"`
	// Extra 保存可持久化到侧车 Manifest 的插件级会话提示（如 share_id、uk、stoken 等）。
	Extra map[string]string `json:"extra,omitempty"`
	// State 保存仅供本进程内复用的插件私有会话对象（不序列化）。
	State any `json:"-"`
}

// IsSingleFile 判断轻量探测结果是否明确为单个普通文件（可走单文件 HTTP 快路径）。
func (r *ShareEnumResult) IsSingleFile() bool {
	return r != nil && r.SingleFile && len(r.Files) == 1
}

// SessionHint 汇总需要写入 Manifest 或传递给 PrepareSession 的会话提示键值。
func (r *ShareEnumResult) SessionHint() map[string]string {
	if r == nil {
		return nil
	}
	out := make(map[string]string, len(r.Extra)+2)
	for k, v := range r.Extra {
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if r.ShareID != "" {
		out["share_id"] = r.ShareID
	}
	if r.UK != "" {
		out["uk"] = r.UK
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EnumProgress 是目录枚举阶段的实时进度快照。
type EnumProgress struct {
	DirsScanned int
	FilesFound  int
	TotalBytes  uint64
}

// Speed 是该身份下直链的服务端限速水平，由账号权益决定，客户端无法绕过。
type Speed uint8

const (
	SpeedUnknown Speed = iota
	// SpeedThrottled：游客或免费档，严格限速。
	SpeedThrottled
	// SpeedBoosted：付费会员，有限加速。
	SpeedBoosted
	// SpeedFull：顶级会员（SVIP 等），基本满速。
	SpeedFull
)

type AccountInfo struct {
	LoggedIn bool
	Speed    Speed
	// Label 是展示名（"SVIP"/"会员"…）。未登录或未知为空。
	Label string
}

// ShareProvider 是网盘提供商插件接口。除 ID/DisplayName/Matches 外都阻塞网络 IO，
// 调用方需放到后台 goroutine；错误文案应面向用户。
type ShareProvider interface {
	ID() string
	DisplayName() string
	// Matches 仅凭 URL 判断这个链接是否归本提供商处理，不发请求。
	Matches(url string) bool
	// CheckLogin 探测登录档位。失败不致命：调用方按 Unknown 继续解析。
	CheckLogin(cookies, ua string) (AccountInfo, error)
	// Resolve：分享链接 → 明文直链列表。
	Resolve(req NetdiskRequest, cookies, ua string) ([]ResolvedFile, error)
	// DownloadUA 是真正拉 dlink 时用的 UA。空 = 沿用解析时的浏览器 UA。
	DownloadUA() string
	// MaxPartSize 是单个 Range 请求的最大字节数。0 = 用引擎默认分片。
	MaxPartSize() uint64
}

// ShareBatchProvider 是支持「目录树枚举」与「按需分批换直链」解耦的扩展接口，
// 用于海量文件/多级文件夹分享，避免一次性换链超时和直链过期。
type ShareBatchProvider interface {
	ShareProvider
	Enumerate(ctx context.Context, req NetdiskRequest, cookies, ua string, onProgress func(EnumProgress)) (*ShareEnumResult, error)
	ResolveBatch(ctx context.Context, sess *ShareEnumResult, items []ShareEnumItem, ua string) ([]ResolvedFile, error)
}

// ShareStreamProvider 是支持「<1s 顶层探测 + 边扫边下流式枚举 + 跳过重扫重建会话」的完整插件接口。
// 新网盘插件实现此接口后，桌面端与 quickgetd 均自动获得边扫边下、断点续传与滑动窗口换链能力。
type ShareStreamProvider interface {
	ShareBatchProvider
	ProbeRoot(ctx context.Context, req NetdiskRequest, cookies, ua string) (*ShareEnumResult, error)
	StreamEnumerate(ctx context.Context, sess *ShareEnumResult, req NetdiskRequest, ua string, onBatch func([]ShareEnumItem), onProgress func(EnumProgress)) error
	PrepareSession(ctx context.Context, req NetdiskRequest, cookies, ua string, meta map[string]string) (*ShareEnumResult, error)
}

// HTTPDownloadOptions 描述拉取单个网盘直链所需的 HTTP 请求参数。
type HTTPDownloadOptions struct {
	UA          string
	Cookies     string
	Referer     string
	MaxPartSize uint64
}

// ShareDownloadPolicy 是可选插件接口：由各网盘自行决定某个直链文件应使用的 UA、分片大小、
// Referer，以及哪些主机允许携带哪些过滤后的 Cookie（避免 Cookie 泄露给无关域名）。
type ShareDownloadPolicy interface {
	DownloadOptions(file ResolvedFile, rawCookies, shareURL, defaultUA string) HTTPDownloadOptions
}

// ShareTransferCleaner 是可选插件接口：用于“转存后下载”兜底方案在完成后清理网盘临时文件。
type ShareTransferCleaner interface {
	CleanupTransfers(ctx context.Context, cookies string, paths []string) error
}

// ResolveDownloadOptions 统一计算下载某个解析直链应使用的 HTTP 参数。
func ResolveDownloadOptions(p ShareProvider, file ResolvedFile, rawCookies, shareURL, defaultUA string) HTTPDownloadOptions {
	if p != nil {
		if policy, ok := p.(ShareDownloadPolicy); ok {
			opts := policy.DownloadOptions(file, rawCookies, shareURL, defaultUA)
			if opts.UA == "" {
				opts.UA = defaultUA
			}
			if opts.Referer == "" {
				opts.Referer = shareURL
			}
			return opts
		}
	}
	opts := HTTPDownloadOptions{
		UA:      defaultUA,
		Referer: shareURL,
	}
	if p != nil {
		if ua := p.DownloadUA(); ua != "" {
			opts.UA = ua
		}
		opts.MaxPartSize = p.MaxPartSize()
	}
	if file.NeedsCookies {
		opts.Cookies = strings.TrimSpace(rawCookies)
	}
	return opts
}

// CleanupProviderTransfers 通过对应网盘插件清理转存临时路径；若未显式匹配且 providerID 为空，
// 默认兜底到已注册的清理器（兼容历史无 provider 字段的百度任务）。
func CleanupProviderTransfers(ctx context.Context, providerID, shareURL, cookies string, paths []string) error {
	if len(paths) == 0 || strings.TrimSpace(cookies) == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	p, ok := FindProvider(providerID, shareURL)
	if !ok && providerID == "" {
		p, ok = FindProvider("baidu", "")
	}
	if !ok {
		return nil
	}
	cleaner, ok := p.(ShareTransferCleaner)
	if !ok {
		return nil
	}
	return cleaner.CleanupTransfers(ctx, cookies, paths)
}

// DirectURLRule 允许网盘插件为直接提交的 CDN 直链（如某网盘下载域）注册默认 UA 与分片上限。
type DirectURLRule func(rawURL string) (ua string, maxPartSize uint64, matched bool)

type namedDirectURLRule struct {
	id   string
	rule DirectURLRule
}

var (
	providersMu    sync.RWMutex
	providers      []ShareProvider
	directURLRules []namedDirectURLRule
)

// RegisterDirectURLRule 注册或替换一条按直链 URL 匹配的默认 HTTP 下载参数规则。
func RegisterDirectURLRule(id string, rule DirectURLRule) {
	id = strings.TrimSpace(id)
	if id == "" || rule == nil {
		return
	}
	providersMu.Lock()
	defer providersMu.Unlock()
	for i := range directURLRules {
		if directURLRules[i].id == id {
			directURLRules[i].rule = rule
			return
		}
	}
	directURLRules = append(directURLRules, namedDirectURLRule{id: id, rule: rule})
}

// UnregisterDirectURLRule 移除指定 ID 的直链规则（供测试或插件热卸载使用）。
func UnregisterDirectURLRule(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	providersMu.Lock()
	defer providersMu.Unlock()
	out := directURLRules[:0]
	for _, item := range directURLRules {
		if item.id != id {
			out = append(out, item)
		}
	}
	directURLRules = out
}

// MatchDirectURLRule 查询是否有已注册插件声明了该直链 URL 的专用 UA / 分片限制。
func MatchDirectURLRule(rawURL string) (ua string, maxPartSize uint64, ok bool) {
	providersMu.RLock()
	rules := append([]namedDirectURLRule(nil), directURLRules...)
	providersMu.RUnlock()
	for _, item := range rules {
		if u, part, matched := item.rule(rawURL); matched {
			return u, part, true
		}
	}
	return "", 0, false
}

// RegisterProvider 动态注册或热替换一个网盘插件（按 ID 去重），线程安全。
// 内置 Go 插件可在 init() 中调用，外部进程插件在启动加载目录时调用。
func RegisterProvider(p ShareProvider) {
	if p == nil || strings.TrimSpace(p.ID()) == "" {
		return
	}
	id := strings.TrimSpace(p.ID())
	providersMu.Lock()
	defer providersMu.Unlock()
	for i := range providers {
		if providers[i].ID() == id {
			providers[i] = p
			return
		}
	}
	providers = append(providers, p)
}

// UnregisterProvider 移除指定 ID 的网盘插件（供测试或插件热卸载使用）。
func UnregisterProvider(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	providersMu.Lock()
	defer providersMu.Unlock()
	out := providers[:0]
	for _, p := range providers {
		if p.ID() != id {
			out = append(out, p)
		}
	}
	providers = out
}

// ListProviders 返回当前已注册网盘插件的只读快照。
func ListProviders() []ShareProvider {
	providersMu.RLock()
	defer providersMu.RUnlock()
	out := make([]ShareProvider, len(providers))
	copy(out, providers)
	return out
}

// FindProvider 按 id 或 URL 找提供商。显式 id 优先。
func FindProvider(id, url string) (ShareProvider, bool) {
	id = strings.TrimSpace(id)
	providersMu.RLock()
	defer providersMu.RUnlock()
	for _, p := range providers {
		if (id != "" && p.ID() == id) || (id == "" && p.Matches(url)) {
			return p, true
		}
	}
	return nil, false
}

// IsSupportedShareURL 判断是否有任何已注册提供商认领该链接。
func IsSupportedShareURL(url string) bool {
	_, ok := FindProvider("", url)
	return ok
}
