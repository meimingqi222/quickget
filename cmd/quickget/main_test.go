package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCLIHelpAndMissingURL(t *testing.T) {
	if code := cliMain([]string{"--help"}); code != 0 {
		t.Fatalf("expected 0 for --help, got %d", code)
	}
	if code := cliMain([]string{"--connections", "4"}); code != 2 {
		t.Fatalf("expected 2 for missing URL, got %d", code)
	}
}

func TestCLIDownloadsHTTPFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cli-payload"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if code := cliMain([]string{"--dir", dir, "--connections", "2", srv.URL + "/hello.bin"}); code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	got, err := os.ReadFile(filepath.Join(dir, "hello.bin"))
	if err != nil || string(got) != "cli-payload" {
		t.Fatalf("got %q err=%v", got, err)
	}
}
