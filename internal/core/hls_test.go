package core

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPicksHighestBandwidth(t *testing.T) {
	text := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2500000\nhigh.m3u8\n"
	if u, ok := pickBestVariant(text, "https://cdn.example/master.m3u8"); !ok || u != "https://cdn.example/high.m3u8" {
		t.Fatalf("got %q", u)
	}
}

func TestParsesMediaSegments(t *testing.T) {
	segs := parseSegments("#EXTM3U\n#EXTINF:4.0,\na.ts\n#EXTINF:4.0,\nb.ts\n", "https://cdn.example/play.m3u8")
	if len(segs) != 2 || segs[0] != "https://cdn.example/a.ts" || segs[1] != "https://cdn.example/b.ts" {
		t.Fatalf("got %v", segs)
	}
}

func TestResolveAbsoluteKeepsItself(t *testing.T) {
	if got := resolveURL("https://a/x.m3u8", "https://b/c.ts"); got != "https://b/c.ts" {
		t.Fatalf("got %q", got)
	}
}

func TestInvalidOrTruncatedDoneMarkerIsNotComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seg-000000")
	os.WriteFile(path, []byte("segment"), 0o644)
	os.WriteFile(doneMarker(path), []byte("done"), 0o644)
	if segmentIsComplete(path) {
		t.Fatal("garbage marker accepted")
	}
	os.WriteFile(doneMarker(path), []byte("3"), 0o644)
	if segmentIsComplete(path) {
		t.Fatal("wrong length accepted")
	}
	os.WriteFile(doneMarker(path), []byte("7\n"), 0o644)
	if !segmentIsComplete(path) {
		t.Fatal("valid marker rejected")
	}
}

func TestUnsupportedFeaturesAreRejected(t *testing.T) {
	for _, s := range []string{`#EXT-X-MAP:URI="init.mp4"`, "#EXT-X-BYTERANGE:100@0", "#EXT-X-KEY:METHOD=SAMPLE-AES"} {
		if unsupportedHLSFeatures(s) == "" {
			t.Errorf("%q accepted", s)
		}
	}
	if unsupportedHLSFeatures("#EXT-X-KEY:METHOD=NONE") != "" {
		t.Error("METHOD=NONE rejected")
	}
}

func TestDefaultHLSFilename(t *testing.T) {
	cases := map[string]string{"https://a/play.m3u8": "play.ts", "https://a/live": "live.ts", "https://a/v.mp4": "v.mp4"}
	for in, want := range cases {
		if got := DefaultHLSFilename(in); got != want {
			t.Errorf("%q -> %q", in, got)
		}
	}
}

func TestFetchFileRejectsShortContentLengthWithoutPublishing(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 1024)
		c.Read(buf)
		c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 5\r\nConnection: close\r\n\r\nabc"))
		c.Close()
	}()
	dir := t.TempDir()
	dest := filepath.Join(dir, "segment")
	client, _ := NewHTTPClient("quickget-test", "")
	if _, err := hlsFetchFile(client, "http://"+ln.Addr().String()+"/segment.ts", dest, "", "", NewControl(), NewDownloadLimiter(0)); err == nil {
		t.Fatal("short body accepted")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("published or leaked files: %v", entries)
	}
}

func TestHLSDownloadConcatenatesSegmentsInOrder(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlow.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=9\nhigh/play.m3u8\n")
	})
	mux.HandleFunc("/high/play.m3u8", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n")
		for i := range 20 {
			fmt.Fprintf(&b, "#EXTINF:1,\nseg%02d.ts\n", i)
		}
		fmt.Fprint(w, b.String())
	})
	mux.HandleFunc("/high/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "[%s]", strings.TrimPrefix(r.URL.Path, "/high/"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	dir := t.TempDir()
	task := NewTask(ProtocolHLS, srv.URL+"/master.m3u8", "master.m3u8", dir, 4, 0, "")
	out := RunTask(&task, "ua", NewLiveProgress(0, 0), NewControl(), NewLiveMeta(), NewDownloadLimiter(0), "")
	if out.Kind != OutcomeCompleted || filepath.Base(out.Path) != "master.ts" {
		t.Fatalf("outcome %+v", out)
	}
	var want bytes.Buffer
	for i := range 20 {
		fmt.Fprintf(&want, "[seg%02d.ts]", i)
	}
	if got, _ := os.ReadFile(out.Path); !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("got %q", got)
	}
	if exists(filepath.Join(dir, "master.hls-tmp")) {
		t.Fatal("temp dir left behind")
	}
}
