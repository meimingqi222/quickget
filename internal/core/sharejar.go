package core

import (
	"net/http"
	"strings"
	"sync"
)

// 分享会话级 Cookie Jar。
//
// 网页端操作流程里，百度在 verify/sharedownload/getvcode 等响应里通过
// Set-Cookie 下发会话凭证（如验证码通过后的放行标记），浏览器会自动回带。
// 我们手工拼装 Cookie 头，这些 Set-Cookie 会全部丢失——表现就是每过一次
// 图形验证码，下一批 sharedownload 又被要求重新验证。
// 用进程内 jar 按分享维度累计这些 cookie，请求时合并、响应时回收。

type shareJar struct {
	mu sync.Mutex
	m  map[string]string
}

var shareJars sync.Map // shareJarKey(referer) -> *shareJar

// shareJarKey 把 referer/分享链接归一化成 jar 键：短链分享取 /s/xxx 路径。
func shareJarKey(referer string) string {
	if i := strings.Index(referer, "/s/"); i >= 0 {
		rest := referer[i:]
		if j := strings.IndexAny(rest, "?#"); j >= 0 {
			rest = rest[:j]
		}
		return rest
	}
	return referer
}

func shareJarOf(referer string) *shareJar {
	if referer == "" {
		return nil
	}
	v, _ := shareJars.LoadOrStore(shareJarKey(referer), &shareJar{m: map[string]string{}})
	return v.(*shareJar)
}

// AbsorbShareCookies 把响应里的 Set-Cookie 收进该分享维度的 jar。
// referer 用请求发出时带的那个（分享流程里即分享链接）。
func AbsorbShareCookies(referer string, cookies []*http.Cookie) {
	jar := shareJarOf(referer)
	if jar == nil {
		return
	}
	jar.mu.Lock()
	defer jar.mu.Unlock()
	for _, c := range cookies {
		if c.Name != "" && c.Value != "" {
			jar.m[c.Name] = c.Value
		}
	}
}

// MergedShareCookies 返回 base Cookie 头合并 jar 后的结果：
// 同名 cookie 以 jar 为准（百度后下发的值更新），jar 独有的追加在末尾。
func MergedShareCookies(referer, base string) string {
	if referer == "" {
		return base
	}
	v, ok := shareJars.Load(shareJarKey(referer))
	if !ok {
		return base
	}
	jar := v.(*shareJar)
	jar.mu.Lock()
	defer jar.mu.Unlock()
	if len(jar.m) == 0 {
		return base
	}
	seen := map[string]bool{}
	var out []string
	for _, part := range strings.Split(base, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name := part
		if i := strings.IndexByte(part, '='); i >= 0 {
			name = part[:i]
		}
		if nv, ok := jar.m[name]; ok {
			part = name + "=" + nv
		}
		seen[name] = true
		out = append(out, part)
	}
	for k, v := range jar.m {
		if !seen[k] {
			out = append(out, k+"="+v)
		}
	}
	return strings.Join(out, "; ")
}
