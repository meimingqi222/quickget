package core

// 本地 HTTP 通道：浏览器扩展投递任务的 Native Messaging 备选路径。
// 端口固定 18666；被占用则安静失败，扩展自动回退 Native Messaging。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	HTTPPort    = 18666
	maxHTTPHead = 16 * 1024
	maxHTTPBody = 4 * 1024 * 1024
	corsHeaders = "Access-Control-Allow-Origin: *\r\n" +
		"Access-Control-Allow-Methods: POST, GET, OPTIONS\r\n" +
		"Access-Control-Allow-Headers: Content-Type\r\n" +
		"Access-Control-Allow-Private-Network: true\r\n"
)

// StartHTTPAPI 在 GUI 启动时拉起；失败不影响其它通道。
func StartHTTPAPI() {
	go func() {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", HTTPPort))
		if err != nil {
			logf("HTTP 通道绑定 %d 失败: %v", HTTPPort, err)
			return
		}
		logf("HTTP 通道已监听 127.0.0.1:%d", HTTPPort)
		serveHTTPAPI(ln)
	}()
}

func serveHTTPAPI(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go handleHTTPAPIConn(conn)
	}
}

func handleHTTPAPIConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	method, path, body, ok := readHTTPAPIRequest(conn)
	if !ok {
		return
	}
	status, payload := routeHTTPAPI(method, path, body)
	_ = writeHTTPAPIResponse(conn, status, payload)
}

func readHTTPAPIRequest(r io.Reader) (string, string, []byte, bool) {
	raw := make([]byte, 0, 2048)
	var buf [2048]byte
	var headEnd int
	for {
		if pos := bytes.Index(raw, []byte("\r\n\r\n")); pos >= 0 {
			headEnd = pos + 4
			break
		}
		if len(raw) > maxHTTPHead {
			return "", "", nil, false
		}
		n, err := r.Read(buf[:])
		if n == 0 || err != nil {
			return "", "", nil, false
		}
		raw = append(raw, buf[:n]...)
	}
	lines := strings.Split(string(raw[:headEnd]), "\r\n")
	if len(lines) == 0 {
		return "", "", nil, false
	}
	parts := strings.Fields(lines[0])
	if len(parts) < 2 {
		return "", "", nil, false
	}
	method, path := parts[0], parts[1]
	contentLength := 0
	for _, line := range lines[1:] {
		if rest, ok := strings.CutPrefix(strings.ToLower(line), "content-length:"); ok {
			contentLength, _ = strconv.Atoi(strings.TrimSpace(rest))
		}
	}
	if contentLength < 0 || contentLength > maxHTTPBody {
		return "", "", nil, false
	}
	body := append([]byte(nil), raw[headEnd:]...)
	for len(body) < contentLength {
		n, err := r.Read(buf[:])
		if n == 0 || err != nil {
			return "", "", nil, false
		}
		body = append(body, buf[:n]...)
	}
	body = body[:contentLength]
	return method, path, body, true
}

func routeHTTPAPI(method, path string, body []byte) (int, []byte) {
	if method == "OPTIONS" {
		return 204, nil
	}
	switch {
	case method == "GET" && path == "/ping":
		return 200, []byte(`{"ok":true}`)
	case method == "POST" && (path == "/job" || path == "/ping"):
		if !json.Valid(body) {
			return 400, []byte(`{"ok":false,"error":"bad json"}`)
		}
		b, _ := json.Marshal(HandleNativeMessage(body))
		return 200, b
	default:
		return 404, []byte(`{"ok":false,"error":"not found"}`)
	}
}

func writeHTTPAPIResponse(w io.Writer, status int, body []byte) error {
	reason := "Internal Error"
	switch status {
	case 200:
		reason = "OK"
	case 204:
		reason = "No Content"
	case 400:
		reason = "Bad Request"
	case 404:
		reason = "Not Found"
	}
	head := fmt.Sprintf("HTTP/1.1 %d %s\r\n%sContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", status, reason, corsHeaders, len(body))
	if _, err := w.Write([]byte(head)); err != nil {
		return err
	}
	_, err := w.Write(body)
	return err
}
