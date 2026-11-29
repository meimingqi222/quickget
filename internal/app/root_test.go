package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
	view "github.com/meimingqi222/quickget/internal/ui"
)

func testSlot() *RuntimeSlot {
	return &RuntimeSlot{
		Ctrl:     core.NewControl(),
		Progress: core.NewLiveProgress(0, 0),
		Meta:     core.NewLiveMeta(),
	}
}

func TestResumeAllClearsInFlightPauseFlags(t *testing.T) {
	var m RuntimeMap
	m.Insert("a", testSlot())
	m.Insert("b", testSlot())
	m.PauseAll()
	if !m.Get("a").Ctrl.IsPause() || !m.Get("b").Ctrl.IsPause() {
		t.Fatal("expected pause flags set")
	}
	m.ResumeAll()
	if m.Get("a").Ctrl.IsPause() || m.Get("b").Ctrl.IsPause() {
		t.Fatal("expected pause flags cleared")
	}
}

func TestBulkThresholdIsThree(t *testing.T) {
	if ShouldConfirmBulk(0) || ShouldConfirmBulk(1) || ShouldConfirmBulk(2) {
		t.Fatal("0..2 must not trigger bulk confirm")
	}
	if !ShouldConfirmBulk(3) || !ShouldConfirmBulk(20) {
		t.Fatal("3+ must trigger bulk confirm")
	}
}

func TestCollectURLsSkipsJunkLines(t *testing.T) {
	raw := "https://a.com/1.zip\nnot a url\nhttps://b.com/2.mp4\nftp://c.com/3.bin\n"
	v := CollectDownloadableURLs(raw)
	if len(v) != 3 {
		t.Fatalf("got %d: %v", len(v), v)
	}
}

func TestBulkPreviewCapsListAndCountsRest(t *testing.T) {
	names := make([]string, 12)
	for i := range names {
		names[i] = "f.bin"
	}
	shown, extra := view.BulkPreview(names)
	if len(shown) != view.BulkPreviewLimit || extra != 4 {
		t.Fatalf("shown=%d extra=%d", len(shown), extra)
	}
}

func TestEnginePauseIsCancellable(t *testing.T) {
	if StatusAfterEnginePause(true) != core.StatusPaused {
		t.Fatal("expected Paused")
	}
	if StatusAfterEnginePause(false) != core.StatusQueued {
		t.Fatal("expected Queued")
	}
}

func TestClipboardSkipsKnownCompletedOrActiveURLs(t *testing.T) {
	dir := t.TempDir()
	completed := core.Task{
		ID:       "1",
		URL:      "https://example.com/file.bin?sid=old",
		Filename: "file.bin",
		SaveDir:  dir,
		Protocol: core.ProtocolHTTP,
		Status:   core.StatusCompleted,
	}
	if err := os.WriteFile(completed.DestPath(), []byte("done"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !ClipboardURLsAreKnown([]core.Task{completed}, []string{"https://example.com/file.bin?sid=new"}) {
		t.Fatal("expected completed task with existing file to be known")
	}
	active := core.Task{
		ID:       "2",
		URL:      "https://example.com/active.bin",
		Filename: "active.bin",
		SaveDir:  dir,
		Protocol: core.ProtocolHTTP,
		Status:   core.StatusDownloading,
	}
	if !ClipboardURLsAreKnown([]core.Task{active}, []string{"https://example.com/active.bin"}) {
		t.Fatal("expected active task to be known")
	}
}

func TestOutcomeFilenameKeepsNestedSharePath(t *testing.T) {
	saveDir := t.TempDir()
	nested := filepath.Join(saveDir, "分享目录", "子目录", "file.zip")
	if got := outcomeFilename(saveDir, nested, "分享目录/子目录/file.zip"); got != "分享目录/子目录/file.zip" {
		t.Fatalf("nested outcome filename = %q", got)
	}
	renamed := filepath.Join(saveDir, "分享目录", "子目录", "server-name.zip")
	if got := outcomeFilename(saveDir, renamed, "分享目录/子目录/file.zip"); got != "分享目录/子目录/server-name.zip" {
		t.Fatalf("renamed nested outcome filename = %q", got)
	}
}

func TestAdoptNetdiskFileUsesStableFsIDAfterRelocation(t *testing.T) {
	dir := t.TempDir()
	settings := core.DefaultSettings()
	settings.SaveDir = dir
	r := NewRoot(settings, nil, func(func()) {}, nil)
	defer r.Close()
	r.tasks = []core.Task{{
		ID: "old", URL: "old", Filename: "资料 (1)/a.zip", SaveDir: dir,
		Protocol: core.ProtocolHTTP, Status: core.StatusCompleted, Referer: "share",
		DedupeKey: "baidu:123",
	}}
	file := core.ResolvedFile{Dlink: "new", Filename: "a.zip", RelativePath: "资料/a.zip", FsID: "123"}
	if _, ok := r.adoptNetdiskFile("share", file, "ua", 0, "", ""); !ok {
		t.Fatal("relocated netdisk file was not adopted")
	}
}

func TestTransferDirAndCleanupScoping(t *testing.T) {
	dir, ok := TransferDir("/QuickGet/tmp/abc123/a.zip")
	if !ok || dir != "/QuickGet/tmp/abc123" {
		t.Fatalf("dir=%q ok=%v", dir, ok)
	}
	dir, ok = TransferDir("/QuickGet/.tmp/abc123/a.zip")
	if !ok || dir != "/QuickGet/.tmp/abc123" {
		t.Fatalf("dir=%q ok=%v", dir, ok)
	}
	if _, ok := TransferDir("/other/a.zip"); ok {
		t.Fatal("outside QuickGet/.tmp must be rejected")
	}

	r := NewRoot(core.DefaultSettings(), []core.Task{
		{
			ID:           "a",
			Status:       core.StatusCompleted,
			CleanupPaths: []string{"/QuickGet/.tmp/batch1/file1.bin"},
		},
		{
			ID:           "b",
			Status:       core.StatusDownloading,
			CleanupPaths: []string{"/QuickGet/.tmp/batch1/file2.bin"},
		},
	}, nil, nil)
	r.saveSettings = nil
	r.persistTasks = nil

	// b 还在下载时，只清理 file1.bin，不能删整个 batch1 目录。
	got := r.transferCleanupRequestPaths("a", []string{"/QuickGet/.tmp/batch1/file1.bin"})
	if !slices.Equal(got, []string{"/QuickGet/.tmp/batch1/file1.bin"}) {
		t.Fatalf("got %v", got)
	}

	// b 完成后，直接删除整个 /QuickGet/.tmp/batch1 目录。
	r.tasks[1].Status = core.StatusCompleted
	got = r.transferCleanupRequestPaths("a", []string{"/QuickGet/.tmp/batch1/file1.bin"})
	if !slices.Equal(got, []string{"/QuickGet/.tmp/batch1"}) {
		t.Fatalf("got %v", got)
	}
}

func TestLeftoverPathsUseLiveTorrentFolderBeforeTaskSync(t *testing.T) {
	dir := t.TempDir()
	task := core.Task{
		ID:        "bt1",
		Filename:  "BT",
		SaveDir:   dir,
		OutputDir: filepath.Join(dir, "BT"),
		Protocol:  core.ProtocolMagnet,
	}
	meta := core.NewLiveMeta()
	realDir := filepath.Join(dir, "Ubuntu")
	meta.SetFilename("Ubuntu")
	meta.SetOutputDir(realDir)

	paths := LeftoverPathsForRemove(task, meta)
	if !slices.Contains(paths, realDir) {
		t.Fatalf("expected %s in %v", realDir, paths)
	}
}

func TestRootRenderAndSelectionFlow(t *testing.T) {
	s := core.DefaultSettings()
	s.SaveDir = t.TempDir()
	r := NewRoot(s, []core.Task{
		{ID: "t1", URL: "https://example.com/1.bin", Filename: "1.bin", SaveDir: s.SaveDir, Protocol: core.ProtocolHTTP, Status: core.StatusPaused},
		{ID: "t2", URL: "https://example.com/2.bin", Filename: "2.bin", SaveDir: s.SaveDir, Protocol: core.ProtocolHTTP, Status: core.StatusCompleted},
	}, nil, nil)
	r.saveSettings = nil
	r.persistTasks = nil

	r.SelectAllVisible([]string{"t1", "t2"})
	if len(r.selectedTasks) != 2 {
		t.Fatalf("expected 2 selected, got %d", len(r.selectedTasks))
	}
	r.ToggleSelectAllVisible([]string{"t1", "t2"})
	if len(r.selectedTasks) != 0 {
		t.Fatalf("expected 0 selected, got %d", len(r.selectedTasks))
	}

	img := ui.Render(r.Render, 1040, 680, 1.0)
	if img == nil || img.Bounds().Dx() != 1040 {
		t.Fatal("render failed")
	}
}

func TestAddCaptureBatchReservesDuplicateNames(t *testing.T) {
	dir := t.TempDir()
	settings := core.DefaultSettings()
	settings.SaveDir = dir
	r := NewRoot(settings, nil, func(func()) {}, nil)
	defer r.Close()
	added := r.addCaptureBatch([]core.CaptureJob{
		{URL: "https://example.com/1", Filename: "dir/file.zip"},
		{URL: "https://example.com/2", Filename: "dir/file.zip"},
	})
	if added != 2 {
		t.Fatalf("added=%d", added)
	}
	if r.tasks[0].Filename == r.tasks[1].Filename {
		t.Fatalf("duplicate filenames: %q", r.tasks[0].Filename)
	}
	if r.tasks[0].Filename != "dir/file.zip" || r.tasks[1].Filename != "dir/file (1).zip" {
		t.Fatalf("filenames=%q,%q", r.tasks[0].Filename, r.tasks[1].Filename)
	}
}
