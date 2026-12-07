package core

// 脱敏出口：百度直链里的 sign / csign / pkey / bkt / ti / dp-logid / fpath 等参数
// 等同于临时凭证（dlink 的 sign 默认 8 小时有效），一旦进日志、错误文本或 API 响应
// 就等于泄漏；`fpath` 还会暴露账号内目录结构。
//
// 结论：**对 http(s) URL 一律只保留 scheme://host/path，整段 query 丢弃**。
// 原因：CDN 直链的凭证参数名不在固定集合里（实测同一 URL 里同时出现 sign/csign/
// pkey/bkt/ti/adg/reqlabel…），用"敏感参数名白名单"很容易漏；而日志/错误文本里
// 真正有排障价值的只有 host（哪个 CDN 节点）和 path（哪个文件）。
//
// 两个唯一出口调用本文件：
//  1. logf（core/log.go）—— 所有日志行；
//  2. quickgetd 的 writeText / 验证码错误文本 —— 所有可能到达浏览器的文本。

import (
	"net/url"
	"regexp"
	"strings"
)

// urlPattern 抓文本里的 http(s) URL。允许逗号（CDN 直链里 vuk 等参数会带逗号），
// 到空白、引号、尖括号或中英文标点为止。
var urlPattern = regexp.MustCompile(`https?://[^\s"'<>\x60（）【】。，；、]+`)

// SafeURL 返回可安全落日志/回响应的 URL：
//   - http(s)：只留 scheme://host/path（query 全丢）；
//   - 其它 scheme（magnet/ftp 等）：去掉 userinfo，其余原样保留（magnet 的 xt 是必要信息）；
//   - 解析失败：截断，绝不整段透出。
func SafeURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" {
		return truncateForRedact(trimmed)
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	if u.Scheme != "http" && u.Scheme != "https" {
		// magnet:?xt=... 这类：query 是标识本身，必须保留。
		if orig, err := url.Parse(trimmed); err == nil {
			orig.User = nil
			return orig.String()
		}
		return u.String()
	}
	return u.String()
}

// ScrubURLs 把文本里出现的每个 URL 逐个脱敏；无 URL 时零成本返回原串。
func ScrubURLs(text string) string {
	if !strings.Contains(text, "://") {
		return text
	}
	return urlPattern.ReplaceAllStringFunc(text, SafeURL)
}

func truncateForRedact(s string) string {
	const max = 160
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
