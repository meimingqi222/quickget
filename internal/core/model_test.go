package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTruncateIsRuneSafe(t *testing.T) {
	if got := Truncate("短名", 22); got != "短名" {
		t.Fatalf("got %q", got)
	}
	if got := Truncate("一二三四", 2); got != "一二…" {
		t.Fatalf("got %q", got)
	}
}

func TestSuggestedConnectionsScales(t *testing.T) {
	cases := []struct {
		size uint64
		max  uint32
		want uint32
	}{{100, 16, 1}, {3_000_000, 16, 4}, {20_000_000, 16, 8}, {200_000_000, 16, 16}, {200_000_000, 4, 4}}
	for _, c := range cases {
		if got := SuggestedConnections(c.size, c.max); got != c.want {
			t.Errorf("SuggestedConnections(%d,%d)=%d want %d", c.size, c.max, got, c.want)
		}
	}
}

func slashed(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = filepath.ToSlash(p)
	}
	return out
}

func hasSuffix(paths []string, suffix string) bool {
	for _, p := range paths {
		if strings.HasSuffix(p, suffix) {
			return true
		}
	}
	return false
}

func contains(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

func tmpRoot() string {
	return filepath.Join(string(filepath.Separator), "tmp")
}

func TestLeftoverPathsIncludeZipSidecars(t *testing.T) {
	task := Task{URL: "https://ex.com/a.SAFE", Filename: "a.SAFE", SaveDir: tmpRoot(), Protocol: ProtocolHTTP, Status: StatusFailed}
	paths := task.LeftoverPaths()
	for _, suffix := range []string{"a.SAFE", "a.SAFE.part", "a.SAFE.qg.json", "a.SAFE.zip", "a.SAFE.zip.part", "a.SAFE.zip.qg.json"} {
		if !hasSuffix(paths, suffix) {
			t.Errorf("missing %s in %v", suffix, paths)
		}
	}
}

func TestDisplayFilesFallsBackToFilename(t *testing.T) {
	task := Task{Filename: "a.bin", Size: 10, Downloaded: 3}
	files := task.DisplayFiles()
	if len(files) != 1 || files[0].Path != "a.bin" || files[0].Size != 10 || files[0].Downloaded != 3 {
		t.Fatalf("got %+v", files)
	}
}

func TestFileDiskPathJoinsMultiFile(t *testing.T) {
	task := Task{Filename: "Album", SaveDir: tmpRoot(), Protocol: ProtocolMagnet,
		Files: []TaskFile{{Path: "a.flac"}, {Path: "b.flac"}}}
	if p := filepath.ToSlash(task.FileDiskPath(task.Files[1])); !strings.HasSuffix(p, "Album/b.flac") {
		t.Fatalf("got %s", p)
	}
}

func magnetTask(filename, saveDir string, files []TaskFile, outputDir string) Task {
	return Task{URL: "magnet:?xt=urn:btih:abc", Filename: filename, SaveDir: saveDir, Protocol: ProtocolMagnet,
		Status: StatusCompleted, Files: files, OutputDir: outputDir}
}

func TestPeersIdleWhenAllZero(t *testing.T) {
	if !(BtPeers{}).IsIdle() || (BtPeers{Live: 1}).IsIdle() {
		t.Fatal("idle detection wrong")
	}
}

func TestDestPathPrefersBtOutputDir(t *testing.T) {
	bt := filepath.Join(tmpRoot(), "BT")
	task := magnetTask("Ubuntu", tmpRoot(), nil, bt)
	if task.DestPath() != bt {
		t.Fatalf("got %s", task.DestPath())
	}
}

func TestLeftoverPathsIncludeBtFolderOnly(t *testing.T) {
	task := magnetTask("Ubuntu", tmpRoot(), []TaskFile{{Path: "a.iso"}, {Path: "docs/readme.txt"}}, filepath.Join(tmpRoot(), "BT"))
	s := slashed(task.LeftoverPaths())
	if !contains(s, "/tmp/BT") {
		t.Fatalf("missing BT folder: %v", s)
	}
	for _, bad := range []string{"/tmp/Ubuntu", "/tmp/a.iso", "/tmp/docs", "/tmp"} {
		if contains(s, bad) {
			t.Errorf("must not trash %s: %v", bad, s)
		}
	}
	if hasSuffix(s, ".zip") {
		t.Errorf("BT task must not include zip sidecars: %v", s)
	}
}

func TestLeftoverPathsDoNotTrashTitleSibling(t *testing.T) {
	task := magnetTask("Ubuntu", tmpRoot(), []TaskFile{{Path: "disk.iso"}}, filepath.Join(tmpRoot(), "BT (1)"))
	s := slashed(task.LeftoverPaths())
	if !contains(s, "/tmp/BT (1)") || contains(s, "/tmp/Ubuntu") || contains(s, "/tmp/disk.iso") {
		t.Fatalf("got %v", s)
	}
}

func TestLeftoverPathsIncludeFlattenedBtFiles(t *testing.T) {
	task := magnetTask("Album", tmpRoot(), []TaskFile{{Path: "Album/a.flac"}, {Path: "Album/b.flac"}}, "")
	s := slashed(task.LeftoverPaths())
	if !contains(s, "/tmp/Album") || contains(s, "/tmp/a.flac") || contains(s, "/tmp") {
		t.Fatalf("got %v", s)
	}
}

func TestLeftoverIgnoresLooseFilesInSaveDir(t *testing.T) {
	root := t.TempDir()
	os.WriteFile(filepath.Join(root, "a.iso"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(root, "docs"), 0o755)
	task := magnetTask("Album", root, []TaskFile{{Path: "a.iso"}, {Path: "docs/readme.txt"}}, "")
	s := task.LeftoverPaths()
	if !contains(s, filepath.Join(root, "Album")) || contains(s, filepath.Join(root, "a.iso")) || contains(s, filepath.Join(root, "docs")) {
		t.Fatalf("got %v", s)
	}
}

func TestLeftoverPathsRejectParentDirEscape(t *testing.T) {
	task := magnetTask("Album", tmpRoot(), []TaskFile{{Path: "../secret.txt"}}, filepath.Join(tmpRoot(), "Album"))
	for _, p := range slashed(task.LeftoverPaths()) {
		if !strings.HasPrefix(p, "/tmp/") || strings.Contains(p, "secret") {
			t.Fatalf("escaped save dir: %s", p)
		}
	}
}

func httpTask(url, filename, saveDir string, status TaskStatus) Task {
	return Task{ID: "1", URL: url, Filename: filename, SaveDir: saveDir, Protocol: ProtocolHTTP, Status: status, Size: 1, Downloaded: 1}
}

func TestAdoptSkipsNewURL(t *testing.T) {
	tasks := []Task{httpTask("https://ex.com/a.zip", "a.zip", tmpRoot(), StatusDownloading)}
	if _, ok := AdoptExistingTask(tasks, "https://ex.com/b.zip", "", "", ""); ok {
		t.Fatal("should not adopt a different resource")
	}
}

func TestAdoptActiveStripsQueryAndMergesCookies(t *testing.T) {
	tasks := []Task{httpTask("https://ex.com/a.zip?sid=old", "a.zip", tmpRoot(), StatusDownloading)}
	r, ok := AdoptExistingTask(tasks, "https://ex.com/a.zip?sid=new", "k=v", "https://ex.com/", "UA")
	if !ok || r != (AdoptResult{AdoptActive, "a.zip"}) {
		t.Fatalf("got %+v %v", r, ok)
	}
	if tasks[0].URL != "https://ex.com/a.zip?sid=new" || tasks[0].Cookies != "k=v" || tasks[0].Status != StatusDownloading {
		t.Fatalf("task not updated: %+v", tasks[0])
	}
}

func TestAdoptRequeuesPaused(t *testing.T) {
	tasks := []Task{httpTask("https://ex.com/a.zip", "a.zip", tmpRoot(), StatusPaused)}
	r, _ := AdoptExistingTask(tasks, "https://ex.com/a.zip", "", "", "")
	if r != (AdoptResult{AdoptRequeued, "a.zip"}) || tasks[0].Status != StatusQueued {
		t.Fatalf("got %+v %v", r, tasks[0].Status)
	}
}

func TestAdoptCompletedFileStillThere(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.zip"), []byte("x"), 0o644)
	tasks := []Task{httpTask("https://ex.com/a.zip?sid=1", "a.zip", dir, StatusCompleted)}
	r, _ := AdoptExistingTask(tasks, "https://ex.com/a.zip?sid=2", "", "", "")
	if r != (AdoptResult{AdoptCompleted, "a.zip"}) || tasks[0].Status != StatusCompleted {
		t.Fatalf("got %+v", r)
	}
}

func TestAdoptCompletedMissingFileRequeues(t *testing.T) {
	tasks := []Task{httpTask("https://ex.com/a.zip", "a.zip", t.TempDir(), StatusCompleted)}
	r, _ := AdoptExistingTask(tasks, "https://ex.com/a.zip", "", "", "")
	if r != (AdoptResult{AdoptRequeued, "a.zip"}) || tasks[0].Status != StatusQueued {
		t.Fatalf("got %+v", r)
	}
}

func TestAdoptPrefersLiveTaskOverCompleted(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.zip"), []byte("x"), 0o644)
	tasks := []Task{
		httpTask("https://ex.com/a.zip", "a.zip", dir, StatusCompleted),
		httpTask("https://ex.com/a.zip", "a (1).zip", dir, StatusDownloading),
	}
	r, _ := AdoptExistingTask(tasks, "https://ex.com/a.zip", "", "", "")
	if r != (AdoptResult{AdoptActive, "a (1).zip"}) {
		t.Fatalf("got %+v", r)
	}
}

// Rust 版写出的 tasks.json 必须能被 Go 版读回，反之亦然。
func TestTaskJSONMatchesRustLayout(t *testing.T) {
	rust := `[{"id":"1","url":"https://ex.com/a.zip","filename":"a.zip","save_dir":"/tmp","protocol":"Http",
		"status":"Paused","size":10,"downloaded":3,"connections":16,"error":null,"created_at":5,
		"started_at":null,"finished_at":null,"referer":null,"cookies":null,"user_agent":null,
		"files":[],"output_dir":null,"max_part_size":4194304,"cleanup_paths":["/QuickGet/tmp/x"],"cleanup_cookies":"BDUSS=1"}]`
	var tasks []Task
	if err := json.Unmarshal([]byte(rust), &tasks); err != nil {
		t.Fatal(err)
	}
	got := tasks[0]
	if got.Status != StatusPaused || got.Protocol != ProtocolHTTP || got.MaxPartSize != 4<<20 || got.CleanupPaths[0] != "/QuickGet/tmp/x" || got.StartedAt != nil {
		t.Fatalf("decoded %+v", got)
	}
	out, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"protocol":"Http"`, `"status":"Paused"`, `"save_dir":"/tmp"`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("missing %s in %s", want, out)
		}
	}
}
