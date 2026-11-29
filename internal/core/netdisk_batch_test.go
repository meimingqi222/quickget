package core

import (
	"path/filepath"
	"testing"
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
			{FsID: "3", RelPath: "sub/fail.zip", Name: "fail.zip", Size: 300, Status: "failed", Error: "403"},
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

	preview := ManifestPreviewFiles(loaded.Items, 3)
	if len(preview) != 3 {
		t.Fatalf("preview len = %d, want 3", len(preview))
	}
	// 优先级：failed > downloading > pending > completed
	if preview[0].Path != "sub/fail.zip" || preview[1].Path != "sub/run.pdf" || preview[2].Path != "sub/wait.zip" {
		t.Fatalf("unexpected preview order: %+v", preview)
	}
}
