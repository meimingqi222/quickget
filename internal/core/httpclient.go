package core

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

const maxRedirects = 16

// HTTPClient 包一层 *http.Client，统一默认头、Cookie 与超时语义。
type HTTPClient struct {
	*http.Client
}

// NewHTTPClient 构造下载与网盘解析共用的客户端：只走 HTTP/1.1、最多跟随 16 次重定向、
// 默认不压缩，并自动回传服务端 Set-Cookie。
//
// 百度分享解析需要同一会话：前端拿 bdstoken、share/list、sharedownload 之间百度会
// 在响应里 Set-Cookie 更新 BDCLND/sekey 等，必须自动回传，否则被风控。调用方显式带
// Cookie 头时以调用方为准，不再混入会话里的 Cookie。
func NewHTTPClient(ua, proxy string) (*HTTPClient, error) {
	return newHTTPClient(ua, proxy, true)
}

// NewHTTPClientNoRedirect 构造不自动跟随 3xx 重定向的客户端（供网盘插件捕获 302 Location 直链）。
func NewHTTPClientNoRedirect(ua, proxy string) (*HTTPClient, error) {
	return newHTTPClient(ua, proxy, false)
}

func newHTTPClient(ua, proxy string, followRedirects bool) (*HTTPClient, error) {
	transport := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		// 多 worker 并发领分片时频繁建连会触发 TLS 握手/慢启动，掉速明显。
		// 提高每 host 空闲连接上限，让 worker 领新分片时能复用已建连接。
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true,
		ForceAttemptHTTP2:   false,
		// 非 nil 的空表关闭 HTTP/2：多连接 Range 需要真正独立的 TCP 连接。
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	if proxy = strings.TrimSpace(proxy); proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("代理地址无效：%s", proxy)
		}
		transport.Proxy = http.ProxyURL(u)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Transport: &sessionTransport{base: transport, jar: jar, ua: ua},
	}
	if followRedirects {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("重定向超过 %d 次", maxRedirects)
			}
			return nil
		}
	} else {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &HTTPClient{client}, nil
}

// sessionTransport 补默认头并维护 Cookie 会话。每一跳重定向都会经过这里。
type sessionTransport struct {
	base http.RoundTripper
	jar  http.CookieJar
	ua   string
}

func (t *sessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if req.Header.Get("User-Agent") == "" && t.ua != "" {
		req.Header.Set("User-Agent", t.ua)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "*/*")
	}
	if req.Header.Get("Accept-Encoding") == "" {
		req.Header.Set("Accept-Encoding", "identity")
	}
	if req.Header.Get("Cookie") == "" {
		for _, c := range t.jar.Cookies(req.URL) {
			req.AddCookie(c)
		}
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if cookies := resp.Cookies(); len(cookies) > 0 {
		t.jar.SetCookies(req.URL, cookies)
	}
	return resp, nil
}

// Response 携带请求的取消函数；关闭 Body 时一并释放超时计时器。
type Response struct {
	*http.Response
	cancel context.CancelFunc
}

func (r *Response) Close() {
	if r == nil {
		return
	}
	if r.Body != nil {
		r.Body.Close()
	}
	r.cancel()
}

// Text 读完正文并关闭响应。
func (r *Response) Text() (string, error) {
	defer r.Close()
	b, err := io.ReadAll(r.Body)
	return string(b), err
}

// Request 描述一次请求。Timeout 覆盖整个请求，包括读取正文；0 表示不限时。
type Request struct {
	Method  string
	URL     string
	Header  http.Header
	Body    string
	Timeout time.Duration
	// Ctx 结束时请求立即中止，通常是下载任务的 Control.Context()。
	Ctx context.Context
}

func (c *HTTPClient) Do(r Request) (*Response, error) {
	parent := r.Ctx
	if parent == nil {
		parent = context.Background()
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if r.Timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, r.Timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if r.Body != "" {
		body = strings.NewReader(r.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, r.URL, body)
	if err != nil {
		cancel()
		return nil, err
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	return &Response{Response: resp, cancel: cancel}, nil
}

// attachAuth 补上 Referer 与 Cookie。非法的 Cookie 头直接丢弃，不让整个请求失败。
func attachAuth(h http.Header, referer, cookies string) http.Header {
	if h == nil {
		h = http.Header{}
	}
	if referer != "" {
		h.Set("Referer", referer)
	}
	if c := strings.TrimSpace(cookies); c != "" && validHeaderValue(c) {
		h.Set("Cookie", c)
	}
	return h
}

// ValidHeaderValue 校验 HTTP 请求头值不含非法控制字符。
func ValidHeaderValue(v string) bool { return validHeaderValue(v) }

func validHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}
