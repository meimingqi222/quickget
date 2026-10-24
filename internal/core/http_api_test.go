package core

import (
	"io"
	"net"
	"strings"
	"testing"
)

func TestParsesMinimalPost(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	defer s.Close()
	go func() {
		_, _ = c.Write([]byte("POST /job HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Length: 13\r\n\r\n{\"ping\":true}"))
	}()
	method, path, body, ok := readHTTPAPIRequest(s)
	if !ok || method != "POST" || path != "/job" || string(body) != `{"ping":true}` {
		t.Fatalf("got ok=%v method=%q path=%q body=%q", ok, method, path, body)
	}
}

func TestEndToEndGetPingOverTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveHTTPAPI(ln)

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET /ping HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	resp, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	text := string(resp)
	if !strings.HasPrefix(text, "HTTP/1.1 200") || !strings.Contains(text, `"ok":true`) || !strings.Contains(text, "Access-Control-Allow-Private-Network") {
		t.Fatalf("unexpected response: %s", text)
	}
}
