package core

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// localOnlyConfig 关掉 DHT、tracker 与端口映射，测试只走本机两端直连。
func localOnlyConfig(dataDir string) *torrent.ClientConfig {
	cfg := btClientConfig(0)
	cfg.DataDir = dataDir
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.NoDefaultPortForwarding = true
	// 关掉 uTP：NoDHT 下 DisableUTP 会让客户端不建 UDP socket，双端只走本机 TCP。
	// uTP 回环偶发把最后几个分片卡死，测试不该赌拥塞控制的状态机。
	cfg.DisableUTP = true
	cfg.ListenHost = func(network string) string {
		if network == "tcp6" || network == "udp6" {
			return "::1"
		}
		return "127.0.0.1"
	}
	return cfg
}

func TestDownloadBTFromLocalSeederUsesTorrentName(t *testing.T) {
	// 种子端的上传读取可能在 Close 之后才收尾，Windows 上文件会被短暂占用，清理时重试。
	seedRoot, err := os.MkdirTemp("", "qg-bt-seed-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for range 50 {
			if os.RemoveAll(seedRoot) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	album := filepath.Join(seedRoot, "Album")
	os.MkdirAll(filepath.Join(album, "disc2"), 0o755)
	files := map[string][]byte{
		"a.bin":       bytes.Repeat([]byte("A"), 300_000),
		"disc2/b.bin": bytes.Repeat([]byte("B"), 70_000),
	}
	for rel, data := range files {
		os.WriteFile(filepath.Join(album, filepath.FromSlash(rel)), data, 0o644)
	}
	info := metainfo.Info{PieceLength: 32 * 1024}
	if err := info.BuildFromFilePath(album); err != nil {
		t.Fatal(err)
	}
	infoBytes, err := bencode.Marshal(&info)
	if err != nil {
		t.Fatal(err)
	}
	mi := &metainfo.MetaInfo{InfoBytes: infoBytes}

	seedCfg := localOnlyConfig(seedRoot)
	seedCfg.Seed = true
	seeder, err := torrent.NewClient(seedCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		seeder.Close()
		<-seeder.Closed()
	}()
	seedSpec, _ := torrent.TorrentSpecFromMetaInfoErr(mi)
	seedSpec.Storage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir:   seedRoot,
		UsePartFiles:    g.Some(false),
		PieceCompletion: storage.NewMapPieceCompletion(),
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	st, _, err := seeder.AddTorrentSpec(seedSpec)
	if err != nil {
		t.Fatal(err)
	}
	<-st.GotInfo()
	if err := st.VerifyData(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-st.Complete().On():
	case <-time.After(5 * time.Second):
		t.Fatal("seeder data not verified complete")
	}

	leecher, err := torrent.NewClient(localOnlyConfig(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	btClientMu.Lock()
	prev := btClient
	btClient = leecher
	btClientMu.Unlock()
	defer func() {
		btClientMu.Lock()
		btClient = prev
		btClientMu.Unlock()
		leecher.Close()
	}()

	dlRoot := t.TempDir()
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s&x.pe=%s", mi.HashInfoBytes().HexString(), seeder.ListenAddrs()[0].String())
	meta := NewLiveMeta()
	progress := NewLiveProgress(0, 0)
	done := make(chan JobOutcome, 1)
	go func() {
		done <- DownloadBT(BTJob{URL: magnet, Dest: filepath.Join(dlRoot, "BT"), Progress: progress, Meta: meta, Ctrl: NewControl()})
	}()
	var out JobOutcome
	select {
	case out = <-done:
	case <-time.After(60 * time.Second):
		for _, lt := range leecher.Torrents() {
			st := lt.Stats()
			t.Logf("leecher torrent info=%v completed=%d/%d active=%d total=%d halfopen=%d", lt.Info() != nil, lt.BytesCompleted(), lt.Length(), st.ActivePeers, st.TotalPeers, st.HalfOpenPeers)
		}
		t.Logf("seeder addrs %v magnet %s progress %d/%d meta %+v", seeder.ListenAddrs(), magnet, progress.Downloaded(), progress.Total(), meta.Snapshot())
		t.Fatal("BT download timed out")
	}
	if out.Kind != OutcomeCompleted {
		t.Fatalf("outcome %+v", out)
	}
	if out.Path != filepath.Join(dlRoot, "Album") || exists(filepath.Join(dlRoot, "BT")) {
		t.Fatalf("output folder %s", out.Path)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(out.Path, filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s mismatch: %v", rel, err)
		}
	}
	if out.Size != 370_000 || progress.Downloaded() != 370_000 {
		t.Fatalf("size %d progress %d", out.Size, progress.Downloaded())
	}
	snap := meta.Snapshot()
	if snap.Filename != "Album" || len(snap.Files) != 2 || snap.OutputDir != out.Path {
		t.Fatalf("meta %+v", snap)
	}
	// 完成的文件必须可写，下载结束后文件夹也不能再被占用：用户要能直接改名或删除。
	if st, err := os.Stat(filepath.Join(out.Path, "a.bin")); err != nil || st.Mode().Perm()&0o200 == 0 {
		t.Fatalf("completed file is read-only: %v", st.Mode())
	}
	if err := os.Rename(out.Path, out.Path+"-moved"); err != nil {
		t.Fatalf("output folder still in use after download: %v", err)
	}
}
