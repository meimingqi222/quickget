package core

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNetdiskManifestRoundTripAndPreviewPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifests", "task-1.json")
	m := &NetdiskManifest{
		ShareID:  "10000000001",
		UK:       "1000000001",
		RootName: "示例目录",
		Items: []NetdiskManifestItem{
			{FsID: "1", RelPath: "done.pdf", Name: "done.pdf", Size: 100, Status: "completed", Downloaded: 100},
			{FsID: "2", RelPath: "sub/wait.zip", Name: "wait.zip", Size: 200, Status: "pending"},
			{FsID: "3", RelPath: "sub/fail.zip", Name: "fail.zip", Size: 300, Status: "failed", Downloaded: 25, Error: "403"},
			{FsID: "4", RelPath: "sub/run.pdf", Name: "run.pdf", Size: 400, Status: "downloading", Downloaded: 50},
		},
	}
	if err := SaveNetdiskManifest(path, m); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadNetdiskManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RootName != "示例目录" || len(loaded.Items) != 4 || loaded.ShareID != "10000000001" {
		t.Fatalf("loaded mismatch: %+v", loaded)
	}

	preview := manifestPreviewFiles(loaded.Items, 3, map[int]*LiveProgress{3: NewLiveProgress(175, 400)})
	want := []TaskFile{
		{Path: "sub/run.pdf", Size: 400, Downloaded: 175, Status: "downloading"},
		{Path: "sub/fail.zip", Size: 300, Downloaded: 25, Status: "failed"},
		{Path: "done.pdf", Size: 100, Downloaded: 100, Status: "completed"},
	}
	if !slices.Equal(preview, want) {
		t.Fatalf("preview = %+v, want %+v", preview, want)
	}
}

type stubBatchProvider struct {
	id           string
	items        []ShareEnumItem
	transferPath string
	cleanMu      sync.Mutex
	cleaned      [][]string
	cleanDone    chan struct{}
	resolveCalls atomic.Int32
}

func (p *stubBatchProvider) ID() string          { return p.id }
func (p *stubBatchProvider) DisplayName() string { return "Stub" }
func (p *stubBatchProvider) Matches(u string) bool {
	return u == "https://stub.example/share"
}
func (p *stubBatchProvider) CheckLogin(string, string) (AccountInfo, error) {
	return AccountInfo{LoggedIn: true, Speed: SpeedFull}, nil
}
func (p *stubBatchProvider) DownloadUA() string  { return "StubUA/1.0" }
func (p *stubBatchProvider) MaxPartSize() uint64 { return 0 }
func (p *stubBatchProvider) Resolve(NetdiskRequest, string, string) ([]ResolvedFile, error) {
	return nil, nil
}
func (p *stubBatchProvider) ProbeRoot(_ context.Context, req NetdiskRequest, _, _ string) (*ShareEnumResult, error) {
	return &ShareEnumResult{Provider: p.id, ShareURL: req.ShareURL, RootName: "StubRoot"}, nil
}
func (p *stubBatchProvider) Enumerate(_ context.Context, req NetdiskRequest, _, _ string, _ func(EnumProgress)) (*ShareEnumResult, error) {
	return &ShareEnumResult{Provider: p.id, ShareURL: req.ShareURL, RootName: "StubRoot", Files: p.items}, nil
}
func (p *stubBatchProvider) StreamEnumerate(_ context.Context, _ *ShareEnumResult, _ NetdiskRequest, _ string, onBatch func([]ShareEnumItem), _ func(EnumProgress)) error {
	onBatch(p.items)
	return nil
}
func (p *stubBatchProvider) PrepareSession(_ context.Context, req NetdiskRequest, _, _ string, _ map[string]string) (*ShareEnumResult, error) {
	return &ShareEnumResult{Provider: p.id, ShareURL: req.ShareURL}, nil
}
func (p *stubBatchProvider) ResolveBatch(_ context.Context, _ *ShareEnumResult, items []ShareEnumItem, _ string) ([]ResolvedFile, error) {
	p.resolveCalls.Add(1)
	out := make([]ResolvedFile, 0, len(items))
	for _, it := range items {
		tp := ""
		if p.transferPath != "" {
			tp = p.transferPath + "/" + it.Name
		}
		out = append(out, ResolvedFile{
			FsID:         it.FsID,
			Filename:     it.Name,
			RelPath:      it.RelPath,
			Size:         it.Size,
			Dlink:        it.Dlink,
			TransferPath: tp,
		})
	}
	return out, nil
}
func (p *stubBatchProvider) CleanupTransfers(_ context.Context, _ string, paths []string) error {
	p.cleanMu.Lock()
	p.cleaned = append(p.cleaned, append([]string(nil), paths...))
	ch := p.cleanDone
	p.cleanMu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	return nil
}

func TestDownloadNetdiskBatchSmallFileConcurrencyAndTransferCleanup(t *testing.T) {
	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	payloadData := bytes.Repeat([]byte("a"), 8*1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(35 * time.Millisecond)
		inFlight.Add(-1)
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payloadData)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payloadData)
	}))
	defer srv.Close()

	items := make([]ShareEnumItem, 10)
	for i := range items {
		name := fmt.Sprintf("f%02d.bin", i)
		items[i] = ShareEnumItem{
			FsID:    fmt.Sprintf("fid-%d", i),
			Name:    name,
			RelPath: name,
			Size:    uint64(len(payloadData)),
			Dlink:   srv.URL + "/" + name,
		}
	}

	stub := &stubBatchProvider{
		id:           "stub-batch",
		items:        items,
		transferPath: "/QuickGet/tmp/batch1",
		cleanDone:    make(chan struct{}),
	}
	RegisterProvider(stub)
	defer UnregisterProvider("stub-batch")

	saveDir := t.TempDir()
	req := NetdiskRequest{Provider: "stub-batch", ShareURL: "https://stub.example/share"}
	task := BuildNetdiskBatchTask(stub, req, "StubRoot", saveDir, 16, "BDUSS=secret", "UA")
	out := DownloadNetdiskBatch(&task, "UA", NewLiveProgress(0, 0), NewControl(), NewLiveMeta(), NewDownloadLimiter(0), "")
	if out.Kind != OutcomeCompleted {
		t.Fatalf("outcome = %+v", out)
	}
	if maxInFlight.Load() <= 3 {
		t.Fatalf("expected small file concurrency > 3, got maxInFlight=%d", maxInFlight.Load())
	}

	// 再单独验证一次不带 Dlink 的 ResolveBatch + TransferPath 引用计数清理。
	stub2 := &stubBatchProvider{
		id:           "stub-batch-clean",
		items:        make([]ShareEnumItem, 4),
		transferPath: "/QuickGet/tmp/batch2",
		cleanDone:    make(chan struct{}),
	}
	for i := range stub2.items {
		name := fmt.Sprintf("c%02d.bin", i)
		stub2.items[i] = ShareEnumItem{
			FsID:    fmt.Sprintf("cfid-%d", i),
			Name:    name,
			RelPath: name,
			Size:    uint64(len(payloadData)),
		}
	}
	// 为 stub2 注入带真实下载链接的 ResolveBatch。
	stub2Wrapper := &stubBatchWithURLProvider{stubBatchProvider: stub2, baseURL: srv.URL}
	RegisterProvider(stub2Wrapper)
	defer UnregisterProvider("stub-batch-clean")

	task2 := BuildNetdiskBatchTask(stub2Wrapper, NetdiskRequest{Provider: "stub-batch-clean", ShareURL: "https://stub.example/share"}, "StubClean", t.TempDir(), 16, "BDUSS=secret", "UA")
	out2 := DownloadNetdiskBatch(&task2, "UA", NewLiveProgress(0, 0), NewControl(), NewLiveMeta(), NewDownloadLimiter(0), "")
	if out2.Kind != OutcomeCompleted {
		t.Fatalf("outcome2 = %+v", out2)
	}
	select {
	case <-stub2.cleanDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for transfer cleanup")
	}
	// 等待一小段时间确认不会多余调用多次 CleanupTransfers。
	time.Sleep(50 * time.Millisecond)
	stub2.cleanMu.Lock()
	defer stub2.cleanMu.Unlock()
	if len(stub2.cleaned) != 1 || len(stub2.cleaned[0]) != 1 || stub2.cleaned[0][0] != "/QuickGet/tmp/batch2" {
		t.Fatalf("expected exactly 1 batch cleanup for /QuickGet/tmp/batch2, got %+v", stub2.cleaned)
	}
}

type stubBatchWithURLProvider struct {
	*stubBatchProvider
	baseURL string
}

func (p *stubBatchWithURLProvider) ResolveBatch(_ context.Context, _ *ShareEnumResult, items []ShareEnumItem, _ string) ([]ResolvedFile, error) {
	p.resolveCalls.Add(1)
	out := make([]ResolvedFile, 0, len(items))
	for _, it := range items {
		out = append(out, ResolvedFile{
			FsID:         it.FsID,
			Filename:     it.Name,
			RelPath:      it.RelPath,
			Size:         it.Size,
			Dlink:        p.baseURL + "/" + it.Name,
			TransferPath: p.transferPath + "/" + it.Name,
		})
	}
	return out, nil
}
