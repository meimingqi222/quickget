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

import "encoding/json"

// NetdiskRequest 是收件箱里的网盘任务请求。Provider 留空时按 ShareURL 自动认领。
type NetdiskRequest struct {
	// Provider 是提供商 id（如 "baidu"）。空 = 自动识别。
	Provider string `json:"provider,omitempty"`
	// ShareURL 是分享页 URL，也是解析请求的 Referer。
	ShareURL string `json:"share_url"`
	// Fids 只下载这些文件 id。空 = 全部普通文件。id 的形态由各家自定义。
	Fids []string `json:"fids"`
	// Sekey 是提取码/访问凭证覆盖；一般留空，由各家从 Cookie 自行提取。
	Sekey *string `json:"sekey"`
	// JSToken 是分享页 window.jsToken。百度 sharedownload 不带它会回加密 list。
	JSToken string `json:"js_token,omitempty"`
}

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
	// FsID 是网盘侧文件 id。sharedownload 批量返回顺序不保证与请求一致，靠它对回分享列表。
	FsID string
	// RelativePath 是分享目录内的相对路径（用 `/` 分隔）；空 = 单文件或平铺保存。
	RelativePath string
	// NeedsCookies 表示 dlink 需要网盘会话 Cookie（分享直链常见）；转存后的 bkt 直链不需要。
	NeedsCookies bool
	// TransferPath 是转存到网盘的路径。下载完成后用于清理网盘临时文件；
	// 空 = 非转存方式获取的直链，无需清理。
	TransferPath string
}

// LocalName 是本地保存用的相对文件名；目录分享保留层级，普通文件就是文件名。
func (f ResolvedFile) LocalName() string {
	if f.RelativePath != "" {
		return f.RelativePath
	}
	return f.Filename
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

var providers = []ShareProvider{Baidu{}}

// FindProvider 按 id 或 URL 找提供商。显式 id 优先。
func FindProvider(id, url string) (ShareProvider, bool) {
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
