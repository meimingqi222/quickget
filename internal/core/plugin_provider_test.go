package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestHelperExternalPluginProcess 充当跨平台外部网盘插件子进程，供本包测试拉起验证真实 stdio/NDJSON 协议。
func TestHelperExternalPluginProcess(t *testing.T) {
	if os.Getenv("QG_TEST_HELPER_PLUGIN") != "1" {
		return
	}
	originURL := os.Getenv("QG_TEST_PLUGIN_ORIGIN")
	in := bufio.NewScanner(os.Stdin)
	if !in.Scan() {
		os.Exit(2)
	}
	var req pluginRequest
	if err := json.Unmarshal(in.Bytes(), &req); err != nil {
		fmt.Fprintf(os.Stdout, `{"ok":false,"error":%q}`+"\n", err.Error())
		os.Exit(0)
	}
	enc := json.NewEncoder(os.Stdout)
	switch req.Action {
	case "check_login":
		_ = enc.Encode(pluginResponse{OK: true, LoggedIn: true, Speed: "full", Label: "SVIP"})
	case "probe":
		_ = enc.Encode(pluginResponse{
			OK:         true,
			RootName:   "插件资料包",
			SingleFile: false,
			Meta:       map[string]string{"stoken": "tok-123"},
		})
	case "prepare":
		_ = enc.Encode(pluginResponse{
			OK:   true,
			Meta: map[string]string{"stoken": req.Meta["stoken"]},
		})
	case "enumerate":
		_ = enc.Encode(pluginStreamEvent{
			Type: "batch",
			Files: []pluginEnumItem{
				{FsID: "f1", Name: "hello.txt", RelPath: "hello.txt", Size: 5},
			},
		})
		_ = enc.Encode(pluginStreamEvent{
			Type: "progress", DirsScanned: 2, FilesFound: 2, TotalBytes: 11,
		})
		_ = enc.Encode(pluginStreamEvent{
			Type: "batch",
			Files: []pluginEnumItem{
				{FsID: "f2", Name: "nested.txt", RelPath: "sub/nested.txt", Size: 6},
			},
		})
		_ = enc.Encode(pluginStreamEvent{
			Type: "done", RootName: "插件资料包", TotalSize: 11,
		})
	case "resolve_batch":
		var out []pluginResolvedFile
		for _, it := range req.Items {
			out = append(out, pluginResolvedFile{
				Dlink:        originURL + "/" + it.FsID,
				Filename:     it.Name,
				RelPath:      it.RelPath,
				Size:         it.Size,
				FsID:         it.FsID,
				NeedsCookies: true,
			})
		}
		_ = enc.Encode(pluginResponse{OK: true, Files: out})
	case "resolve":
		_ = enc.Encode(pluginResponse{
			OK: true,
			Files: []pluginResolvedFile{{
				Dlink:        originURL + "/f1",
				Filename:     "hello.txt",
				RelPath:      "hello.txt",
				Size:         5,
				FsID:         "f1",
				NeedsCookies: true,
			}},
		})
	case "cleanup":
		_ = enc.Encode(pluginResponse{OK: true})
	default:
		_ = enc.Encode(pluginResponse{OK: false, Error: "unknown action: " + req.Action})
	}
	os.Exit(0)
}

func TestExternalPluginWildcardAndCookieDomainBoundary(t *testing.T) {
	if !matchWildcardURL("https://pan.example.com/s/*", "https://pan.example.com/s/abc123?pwd=1") {
		t.Fatal("wildcard did not match valid share url")
	}
	if matchWildcardURL("https://pan.example.com/s/*", "https://evil.example.com/s/abc") {
		t.Fatal("wildcard matched wrong host")
	}
	if !urlMatchesCookieDomains("https://dl.example.com/file/1", []string{".example.com"}) {
		t.Fatal("cookie domain should match subdomain")
	}
	if urlMatchesCookieDomains("https://evilexample.com/file/1", []string{".example.com"}) {
		t.Fatal("cookie domain must not match lookalike host")
	}
}

func TestExternalPluginLoadAndStreamBatchDownload(t *testing.T) {
	var hdrMu sync.Mutex
	var gotCookie, gotUA string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdrMu.Lock()
		gotCookie = r.Header.Get("Cookie")
		gotUA = r.Header.Get("User-Agent")
		hdrMu.Unlock()
		switch r.URL.Path {
		case "/f1":
			_, _ = w.Write([]byte("hello"))
		case "/f2":
			_, _ = w.Write([]byte("nested"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()

	t.Setenv("QG_TEST_HELPER_PLUGIN", "1")
	t.Setenv("QG_TEST_PLUGIN_ORIGIN", origin.URL)

	pluginDir := t.TempDir()
	subDir := filepath.Join(pluginDir, "demo-pan")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := ExternalPluginManifest{
		ID:            "demo-pan",
		DisplayName:   "示例外部网盘",
		URLPatterns:   []string{"https://pan.demo.example/s/*"},
		Command:       []string{os.Args[0], "-test.run=TestHelperExternalPluginProcess"},
		DownloadUA:    "DemoPanUA/1.0",
		CookieDomains: []string{"127.0.0.1", "localhost"},
		Capabilities:  []string{"check_login", "stream", "cleanup"},
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "plugin.json"), rawManifest, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded, errs := LoadExternalProviders(pluginDir)
	if len(errs) > 0 || len(loaded) != 1 || loaded[0] != "demo-pan" {
		t.Fatalf("LoadExternalProviders: loaded=%v errs=%v", loaded, errs)
	}
	defer UnregisterProvider("demo-pan")

	p, ok := FindProvider("", "https://pan.demo.example/s/folder1")
	if !ok || p.ID() != "demo-pan" {
		t.Fatalf("FindProvider failed: ok=%v p=%v", ok, p)
	}
	if _, ok := p.(ShareStreamProvider); !ok {
		t.Fatal("expected external provider with stream capability to implement ShareStreamProvider")
	}
	if _, ok := p.(ShareTransferCleaner); !ok {
		t.Fatal("expected external provider with cleanup capability to implement ShareTransferCleaner")
	}

	acc, err := p.CheckLogin("SID=demo", "UA")
	if err != nil || !acc.LoggedIn || acc.Speed != SpeedFull || acc.Label != "SVIP" {
		t.Fatalf("CheckLogin mismatch: %+v err=%v", acc, err)
	}
	if err := CleanupProviderTransfers(context.Background(), "demo-pan", "", "SID=demo", []string{"/tmp/x"}); err != nil {
		t.Fatalf("CleanupProviderTransfers failed: %v", err)
	}

	// 端到端通过通用 DownloadNetdiskBatch 驱动外部插件完成「边扫边下」多级目录下载。
	outRoot := t.TempDir()
	manifestPath := filepath.Join(t.TempDir(), "manifests", "demo-task.json")
	task := &Task{
		ID:          "demo-task",
		URL:         "https://pan.demo.example/s/folder1",
		Filename:    "插件资料包",
		SaveDir:     outRoot,
		OutputDir:   filepath.Join(outRoot, "插件资料包"),
		Protocol:    ProtocolNetdisk,
		Connections: 2,
		Cookies:     "SID=demo-cookie",
		Netdisk: &NetdiskTaskMeta{
			Provider:     "demo-pan",
			ShareURL:     "https://pan.demo.example/s/folder1",
			ManifestPath: manifestPath,
			Scanning:     true,
		},
	}
	prog := NewLiveProgress(0, 0)
	ctrl := NewControl()
	meta := NewLiveMeta()
	outcome := DownloadNetdiskBatch(task, "DefaultUA/1.0", prog, ctrl, meta, NewDownloadLimiter(0), "")
	if outcome.Kind != OutcomeCompleted {
		t.Fatalf("DownloadNetdiskBatch outcome = %+v, want Completed", outcome)
	}
	hdrMu.Lock()
	cookieSnap, uaSnap := gotCookie, gotUA
	hdrMu.Unlock()
	if cookieSnap != "SID=demo-cookie" || uaSnap != "DemoPanUA/1.0" {
		t.Fatalf("download headers mismatch: cookie=%q ua=%q", cookieSnap, uaSnap)
	}
	b1, err := os.ReadFile(filepath.Join(task.OutputDir, "hello.txt"))
	if err != nil || string(b1) != "hello" {
		t.Fatalf("hello.txt mismatch: %q %v", string(b1), err)
	}
	b2, err := os.ReadFile(filepath.Join(task.OutputDir, "sub", "nested.txt"))
	if err != nil || string(b2) != "nested" {
		t.Fatalf("sub/nested.txt mismatch: %q %v", string(b2), err)
	}
	saved, err := LoadNetdiskManifest(manifestPath)
	if err != nil || saved.Incomplete || len(saved.Items) != 2 || saved.Meta["stoken"] != "tok-123" {
		t.Fatalf("saved manifest mismatch: %+v err=%v", saved, err)
	}
}
