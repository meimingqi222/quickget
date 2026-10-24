package core

// BitTorrent：磁力链接与 .torrent 文件。
//
// 进程内共用一个 anacrolix/torrent 客户端。下完就从客户端里拿掉，不长期做种。

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	_ "github.com/meimingqi222/quickget/internal/btinit"

	g "github.com/anacrolix/generics"
	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// btPeerLimit 是单种子 Peer 上限。热门种子抬高一点才能把带宽打满。
const btPeerLimit = 200

// extraPublicTrackers 是公共 UDP tracker。磁力链接 tracker 少时补上，加快找人。
var extraPublicTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://tracker.moeking.me:6969/announce",
	"udp://explodie.org:6969/announce",
}

func btClientConfig(listenPort int) *torrent.ClientConfig {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = DefaultDownloadDir()
	cfg.ListenPort = listenPort
	cfg.EstablishedConnsPerTorrent = btPeerLimit
	cfg.ExtendedHandshakeClientVersion = "QuickGet/" + Version
	cfg.HTTPUserAgent = "QuickGet/" + Version
	cfg.Slogger = slog.New(slog.NewTextHandler(io.Discard, nil))
	return cfg
}

var (
	btClientMu sync.Mutex
	btClient   *torrent.Client
)

func btSession() (*torrent.Client, error) {
	btClientMu.Lock()
	defer btClientMu.Unlock()
	if btClient != nil {
		return btClient, nil
	}
	cfg := btClientConfig(42069)
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		logf("BT 默认端口监听失败，改用随机端口：%v", err)
		cl, err = torrent.NewClient(btClientConfig(0))
		if err != nil {
			return nil, fmt.Errorf("无法启动 BT 会话：%v", err)
		}
	}
	logf("BT 会话已启动（TCP+uTP 入站，UPnP，Peer 上限 %d）", btPeerLimit)
	btClient = cl
	return cl, nil
}

type BTJob struct {
	URL      string
	Dest     string
	Progress *LiveProgress
	Meta     *LiveMeta
	Ctrl     *Control
}

// torrentSpec 把磁力链接、本地 .torrent 路径或 .torrent 下载地址统一成 TorrentSpec。
func torrentSpec(raw string, ctrl *Control) (*torrent.TorrentSpec, error) {
	if strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		return torrent.TorrentSpecFromMagnetUri(raw)
	}
	var mi *metainfo.MetaInfo
	var err error
	switch local, isLocal := localTorrentPath(raw); {
	case isLocal:
		mi, err = metainfo.LoadFromFile(local)
	default:
		mi, err = fetchTorrentFile(raw, ctrl)
	}
	if err != nil {
		return nil, err
	}
	return torrent.TorrentSpecFromMetaInfoErr(mi)
}

func localTorrentPath(raw string) (string, bool) {
	if st, err := os.Stat(raw); err == nil && st.Mode().IsRegular() {
		return raw, true
	}
	rest, ok := strings.CutPrefix(raw, "file://")
	if !ok {
		return "", false
	}
	decoded := percentDecodeLossy(rest)
	if trimmed := strings.TrimLeft(decoded, "/"); runtime.GOOS == "windows" && len(trimmed) >= 2 && trimmed[1] == ':' {
		return trimmed, true
	}
	return decoded, true
}

func fetchTorrentFile(raw string, ctrl *Control) (*metainfo.MetaInfo, error) {
	client, err := NewHTTPClient(DefaultUA(), "")
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(Request{URL: raw, Timeout: 60 * time.Second, Ctx: ctrl.Context()})
	if err != nil {
		return nil, err
	}
	defer resp.Close()
	if !isSuccess(resp.StatusCode) {
		return nil, fmt.Errorf("下载种子文件失败：HTTP %s", resp.Status)
	}
	return metainfo.Load(io.LimitReader(resp.Body, 64<<20))
}

func isPaddingFile(fi metainfo.FileInfo) bool { return strings.Contains(fi.Attr, "p") }

func infoFiles(info *metainfo.Info) []TaskFile {
	var out []TaskFile
	for _, fi := range info.UpvertedFiles() {
		if isPaddingFile(fi) {
			continue
		}
		out = append(out, TaskFile{Path: fi.DisplayPath(info), Size: uint64(fi.Length)})
	}
	return out
}

func torrentFiles(t *torrent.Torrent) []TaskFile {
	if t.Info() == nil {
		return nil
	}
	var out []TaskFile
	for _, f := range t.Files() {
		if isPaddingFile(f.FileInfo()) {
			continue
		}
		out = append(out, TaskFile{
			Path:       strings.ReplaceAll(f.DisplayPath(), `\`, "/"),
			Size:       uint64(f.Length()),
			Downloaded: uint64(max(f.BytesCompleted(), 0)),
		})
	}
	return out
}

func torrentDisplayName(t *torrent.Torrent, files []TaskFile) (string, bool) {
	if s := SanitizeFilename(t.Name()); s != "" && !IsBtPlaceholder(s) {
		return s, true
	}
	return nameFromFiles(files)
}

func splitSlashes(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
}

func nameFromFiles(files []TaskFile) (string, bool) {
	switch len(files) {
	case 0:
		return "", false
	case 1:
		parts := splitSlashes(files[0].Path)
		last := files[0].Path
		if len(parts) > 0 {
			last = parts[len(parts)-1]
		}
		if s := SanitizeFilename(last); s != "" && !IsBtPlaceholder(s) {
			return s, true
		}
		return "", false
	}
	root := ""
	for i, f := range files {
		parts := splitSlashes(f.Path)
		if len(parts) == 0 {
			continue
		}
		if i == 0 || root == "" {
			root = parts[0]
		} else if parts[0] != root {
			return "", false
		}
	}
	if s := SanitizeFilename(root); s != "" && !IsBtPlaceholder(s) {
		return s, true
	}
	return "", false
}

func publishMeta(t *torrent.Torrent, meta *LiveMeta, dir string) {
	files := torrentFiles(t)
	if name, ok := torrentDisplayName(t, files); ok {
		if meta.Snapshot().Filename != name {
			logf("BT 标题: %s", name)
		}
		meta.SetFilename(name)
	}
	if len(files) > 0 {
		meta.SetFiles(files)
	}
	meta.SetOutputDir(dir)
	st := t.Stats()
	var utp uint32
	for _, pc := range t.PeerConns() {
		if strings.Contains(pc.Network, "udp") || strings.Contains(pc.Network, "utp") {
			utp++
		}
	}
	live := uint32(max(st.ActivePeers, 0))
	meta.SetPeers(BtPeers{
		Live:       live,
		LiveTCP:    live - min(utp, live),
		LiveUTP:    min(utp, live),
		Connecting: uint32(max(st.HalfOpenPeers, 0)),
		Seen:       uint32(max(st.TotalPeers, 0)),
	})
}

func pickTorrentName(metaName string, files []TaskFile, dest string) string {
	if s := SanitizeFilename(metaName); s != "" && !IsBtPlaceholder(s) {
		return s
	}
	if n, ok := nameFromFiles(files); ok {
		return n
	}
	if base := filepath.Base(dest); base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	return "BT"
}

// prepareBtFolder 在元数据到了时把占位目录改成种子真名。目录还不存在时只返回目标路径，
// 不先建成 `BT`。
func prepareBtFolder(dest, name string) string {
	parent := filepath.Dir(dest)
	name = strings.TrimSpace(name)
	if name == "" || IsBtPlaceholder(name) || filepath.Base(dest) == name {
		return dest
	}
	_, target := UniquePath(parent, name)
	if target == dest {
		return dest
	}
	if !exists(dest) {
		return target
	}
	if err := os.Rename(dest, target); err != nil {
		logf("BT 文件夹改名失败 %s -> %s：%v", dest, target, err)
		return dest
	}
	return target
}

// settleBtFolder 在下载结束后再兜一次：客户端已释放文件句柄，占位名还能改。
func settleBtFolder(folder, name string) string {
	if name == "" {
		return folder
	}
	return prepareBtFolder(folder, name)
}

func DownloadBT(job BTJob) JobOutcome {
	interrupted := func() JobOutcome {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.Progress.Total())
	}
	cl, err := btSession()
	if err != nil {
		return Failed(err.Error())
	}
	if job.Ctrl.Interrupted() {
		return interrupted()
	}
	logf("BT 解析 %s", job.URL)
	spec, err := torrentSpec(job.URL, job.Ctrl)
	if err != nil {
		if job.Ctrl.Interrupted() {
			return interrupted()
		}
		return Failed(err.Error())
	}

	// 输出目录要等元数据到了才定：存储层打开种子时才拿到 info，这里按种子真名
	// 改好文件夹名再把文件放进去，和单个下载目录的布局一致。
	var dirMu sync.Mutex
	dir := job.Dest
	dirErr := error(nil)
	spec.Storage = storage.NewFileOpts(storage.NewFileClientOpts{
		ClientBaseDir: job.Dest,
		TorrentDirMaker: func(_ string, info *metainfo.Info, _ metainfo.Hash) string {
			dirMu.Lock()
			defer dirMu.Unlock()
			files := infoFiles(info)
			name := pickTorrentName(info.BestName(), files, job.Dest)
			dir = prepareBtFolder(job.Dest, name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				dirErr = fmt.Errorf("无法创建下载目录：%v", err)
			}
			job.Meta.SetFilename(name)
			if len(files) > 0 {
				job.Meta.SetFiles(files)
			}
			job.Meta.SetOutputDir(dir)
			return dir
		},
		// 不用 .part 文件：它在完成时会把成品设为只读，下载器的用户不该碰到这种文件。
		// 完成度只放内存、每次下载重建：续传时按磁盘上的实际数据重新校验，不会把
		// 换了目录或被删掉的文件当成已完成。
		UsePartFiles:    g.Some(false),
		PieceCompletion: storage.NewMapPieceCompletion(),
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		FilePathMaker: func(o storage.FilePathMakerOpts) string {
			if o.Info.IsDir() {
				return filepath.Join(o.File.BestPath()...)
			}
			return o.Info.BestName()
		},
	})
	currentDir := func() (string, error) {
		dirMu.Lock()
		defer dirMu.Unlock()
		return dir, dirErr
	}

	// 同一个种子还挂在客户端上（上次异常退出），先摘掉，保证用的是这次的输出目录。
	if old, ok := cl.Torrent(spec.InfoHash); ok {
		old.Drop()
	}
	t, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		return Failed(err.Error())
	}
	defer t.Drop()

	select {
	case <-t.GotInfo():
	case <-job.Ctrl.Context().Done():
		return interrupted()
	}
	if info := t.Info(); info.Private == nil || !*info.Private {
		t.AddTrackers([][]string{extraPublicTrackers})
	}
	if _, err := currentDir(); err != nil {
		return Failed(err.Error())
	}
	logf("BT 加入 %s", job.URL)
	t.DownloadAll()

	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		d, _ := currentDir()
		publishMeta(t, job.Meta, d)
		total := uint64(max(t.Length(), 0))
		done := uint64(max(t.BytesCompleted(), 0))
		if total > 0 {
			job.Progress.SetTotal(total)
		}
		job.Progress.SetDownloaded(done)
		if total > 0 && done >= total {
			break
		}
		select {
		case <-ticker.C:
		case <-job.Ctrl.Context().Done():
			d, _ := currentDir()
			publishMeta(t, job.Meta, d)
			return interrupted()
		case <-cl.Closed():
			return Failed("BT 会话已关闭")
		}
	}

	folder, _ := currentDir()
	files := torrentFiles(t)
	name, _ := torrentDisplayName(t, files)
	size := max(uint64(max(t.Length(), 0)), job.Progress.Downloaded())
	// 先摘掉种子释放文件句柄，再给文件夹改名。
	t.Drop()
	return Completed(size, settleBtFolder(folder, name))
}

func DefaultBTFilename(u string) string {
	if name := FilenameFromSource(u); name != "" {
		return name
	}
	return FilenameFromMagnet(u)
}
