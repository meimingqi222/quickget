// Package core 是领域模型与下载引擎。这一层不依赖界面。
package core

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type TaskStatus uint8

const (
	StatusQueued TaskStatus = iota
	StatusProbing
	StatusDownloading
	StatusPaused
	StatusCompleted
	StatusFailed
	StatusCancelled
)

// 与 Rust 版 tasks.json 的枚举名保持一致，旧任务文件可直接读回。
var taskStatusNames = [...]string{"Queued", "Probing", "Downloading", "Paused", "Completed", "Failed", "Cancelled"}

func (s TaskStatus) String() string {
	if int(s) < len(taskStatusNames) {
		return taskStatusNames[s]
	}
	return "Unknown"
}

func (s TaskStatus) MarshalJSON() ([]byte, error) { return json.Marshal(s.String()) }

func (s *TaskStatus) UnmarshalJSON(b []byte) error {
	var name string
	if err := json.Unmarshal(b, &name); err != nil {
		return err
	}
	for i, n := range taskStatusNames {
		if n == name {
			*s = TaskStatus(i)
			return nil
		}
	}
	return fmt.Errorf("未知任务状态：%s", name)
}

func (s TaskStatus) IsActive() bool { return s == StatusProbing || s == StatusDownloading }

func (s TaskStatus) IsOpen() bool {
	return s == StatusQueued || s == StatusProbing || s == StatusDownloading || s == StatusPaused
}

type Task struct {
	ID         string     `json:"id"`
	URL        string     `json:"url"`
	Filename   string     `json:"filename"`
	SaveDir    string     `json:"save_dir"`
	Protocol   Protocol   `json:"protocol"`
	Status     TaskStatus `json:"status"`
	Size       uint64     `json:"size"`
	Downloaded uint64     `json:"downloaded"`
	// Connections 是单任务最大连接数。
	Connections uint32 `json:"connections"`
	Error       string `json:"error,omitempty"`
	CreatedAt   int64  `json:"created_at"`
	// StartedAt 是本次下载尝试实际开始的时间；排队期间不计入耗时。
	StartedAt  *int64 `json:"started_at,omitempty"`
	FinishedAt *int64 `json:"finished_at,omitempty"`
	Referer    string `json:"referer,omitempty"`
	// Cookies 是浏览器扩展带过来的 Cookie 头，登录态下载靠它。
	Cookies string `json:"cookies,omitempty"`
	// UserAgent 覆盖设置里的 UA。扩展会带上浏览器真实 UA。
	UserAgent string `json:"user_agent,omitempty"`
	// Files 是 BT 种子里的文件。HTTP/FTP/HLS 通常为空，界面会用主文件名顶上。
	Files []TaskFile `json:"files,omitempty"`
	// OutputDir 是 BT 实际落盘目录。标题换成种子真名后 DestPath 仍指向这个文件夹。
	OutputDir string `json:"output_dir,omitempty"`
	// MaxPartSize 是单个 Range 请求的最大字节数，0 表示按连接数均分。
	// 百度 PCS 直链对单次 Range > 4MB 回 31326 风控，需限制每片大小。
	MaxPartSize uint64 `json:"max_part_size,omitempty"`
	// CleanupPaths 是下载完成后需清理的网盘转存临时文件。
	CleanupPaths []string `json:"cleanup_paths,omitempty"`
	// CleanupCookies 是清理转存文件用的网盘 Cookie。
	CleanupCookies string `json:"cleanup_cookies,omitempty"`
	// Netdisk 是多文件/文件夹网盘聚合任务的元数据（ProtocolNetdisk 时有效）。
	Netdisk *NetdiskTaskMeta `json:"netdisk,omitempty"`
	// CaptchaHandler 仅由交互入口注入，不持久化。
	CaptchaHandler func(*CaptchaError) (string, error) `json:"-"`
	// Peers 是当前 Peer 快照，只给界面看，不写任务文件。
	Peers BtPeers `json:"-"`
}

// NetdiskTaskMeta 记录聚合网盘任务的分享来源、Manifest 侧车路径与汇总计数。
type NetdiskTaskMeta struct {
	Provider       string               `json:"provider"`
	ShareURL       string               `json:"share_url"`
	Dir            string               `json:"dir,omitempty"`
	Sekey          string               `json:"sekey,omitempty"`
	JSToken        string               `json:"js_token,omitempty"`
	BaiduSignature *BaiduShareSignature `json:"-"`
	ManifestPath   string               `json:"manifest_path,omitempty"`
	TotalFiles     int                  `json:"total_files,omitempty"`
	CompletedFiles int                  `json:"completed_files,omitempty"`
	FailedFiles    int                  `json:"failed_files,omitempty"`
	Scanning       bool                 `json:"-"`
	InitialSession *ShareEnumResult     `json:"-"`
}

// BtPeers 是 BT 节点汇总。Tracker / DHT / 入站都算进这里。
type BtPeers struct {
	Live, LiveTCP, LiveUTP, Connecting, Seen uint32
}

func (p BtPeers) IsIdle() bool { return p.Live == 0 && p.Connecting == 0 && p.Seen == 0 }

type TaskFile struct {
	Path       string `json:"path"`
	Size       uint64 `json:"size"`
	Downloaded uint64 `json:"downloaded"`
	Status     string `json:"status,omitempty"`
}

// NewTask 构造一个新下载任务，填入最常用的字段；调用方可再覆盖其余公开字段。
func NewTask(protocol Protocol, url, filename, saveDir string, connections uint32, maxPartSize uint64, outputDir string) Task {
	now := time.Now().Unix()
	return Task{
		ID:          uuid.NewString(),
		URL:         url,
		Filename:    filename,
		SaveDir:     saveDir,
		Protocol:    protocol,
		Status:      StatusDownloading,
		Connections: connections,
		CreatedAt:   now,
		StartedAt:   &now,
		OutputDir:   outputDir,
		MaxPartSize: maxPartSize,
	}
}

func (t *Task) DestPath() string {
	if (t.Protocol == ProtocolMagnet || t.Protocol == ProtocolNetdisk) && t.OutputDir != "" {
		return t.OutputDir
	}
	return filepath.Join(t.SaveDir, t.Filename)
}

func (t *Task) PartPath() string { return t.DestPath() + ".part" }

func (t *Task) MetaPath() string { return t.DestPath() + ".qg.json" }

// LeftoverPaths 是删除任务时送进废纸篓的路径：成品、.part、.qg.json、HLS 临时目录。
// BT 只收任务自己的文件夹，不扫下载根目录里的同名文件。
func (t *Task) LeftoverPaths() []string {
	dest := t.DestPath()
	var out []string
	push := func(p string) {
		if p == "" || p == t.SaveDir || !pathWithin(p, t.SaveDir) {
			return
		}
		for _, existing := range out {
			if existing == p {
				return
			}
		}
		out = append(out, p)
	}
	push(dest)
	if t.OutputDir != "" {
		push(t.OutputDir)
	}
	if t.Protocol == ProtocolMagnet || t.Protocol == ProtocolNetdisk {
		return out
	}
	push(filepath.Join(t.SaveDir, t.Filename))
	push(t.PartPath())
	push(t.MetaPath())
	if !strings.HasSuffix(strings.ToLower(t.Filename), ".zip") {
		zip := filepath.Join(t.SaveDir, t.Filename+".zip")
		push(zip)
		push(zip + ".part")
		push(zip + ".qg.json")
	}
	push(dest + ".hls-tmp")
	push(filepath.Join(t.SaveDir, fileStem(dest)+".hls-tmp"))
	return out
}

// pathWithin 按路径分量判断 p 是否位于 root 之下（含 root 本身）。
func pathWithin(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func (t *Task) Fraction() float32 {
	if t.Size == 0 {
		if t.Status == StatusCompleted {
			return 1
		}
		return 0
	}
	f := float64(t.Downloaded) / float64(t.Size)
	return float32(min(max(f, 0), 1))
}

func (t *Task) ElapsedSecs() (uint64, bool) {
	var start int64
	switch {
	case t.StartedAt != nil:
		start = *t.StartedAt
	case t.CreatedAt > 0:
		start = t.CreatedAt
	default:
		return 0, false
	}
	if t.FinishedAt == nil {
		return 0, false
	}
	return uint64(max(*t.FinishedAt-start, 1)), true
}

func (t *Task) AverageSpeed() (uint64, bool) {
	elapsed, ok := t.ElapsedSecs()
	if !ok {
		return 0, false
	}
	bytes := t.Size
	if bytes == 0 {
		bytes = t.Downloaded
	}
	if bytes == 0 {
		return 0, false
	}
	return bytes / elapsed, true
}

// DisplayFiles 是详情面板用的文件列表。BT 用种子清单；其它协议就是目标文件本身。
func (t *Task) DisplayFiles() []TaskFile {
	if len(t.Files) > 0 {
		return append([]TaskFile(nil), t.Files...)
	}
	return []TaskFile{{Path: t.Filename, Size: t.Size, Downloaded: t.Downloaded}}
}

func (t *Task) FileDiskPath(file TaskFile) string {
	rel, ok := safeRelative(file.Path)
	if !ok {
		return t.DestPath()
	}
	switch {
	case t.Protocol == ProtocolMagnet || t.Protocol == ProtocolNetdisk:
		nested := filepath.Join(t.DestPath(), rel)
		if exists(nested) {
			return nested
		}
		if t.Protocol == ProtocolMagnet {
			if flat := filepath.Join(t.SaveDir, rel); exists(flat) {
				return flat
			}
		}
		return nested
	case len(t.Files) <= 1:
		return t.DestPath()
	default:
		return filepath.Join(t.DestPath(), rel)
	}
}

type AdoptKind uint8

const (
	// AdoptActive：排队 / 探测 / 下载中，只更新凭证，不新建。
	AdoptActive AdoptKind = iota
	// AdoptRequeued：暂停 / 失败 / 取消，或已完成但文件没了，重新入队。
	AdoptRequeued
	// AdoptCompleted：已完成且目标还在，不重下。
	AdoptCompleted
)

type AdoptResult struct {
	Kind AdoptKind
	Name string
}

// AdoptExistingTask：同一资源（去掉 sid 等 query）已在列表里时更新凭证，失败的重新排队。
// 已完成且文件还在则保持完成；文件没了则重新入队。
func AdoptExistingTask(tasks []Task, url, cookies, referer, ua string) (AdoptResult, bool) {
	key := URLIdentity(url)
	idx := -1
	for i := range tasks {
		if tasks[i].Status != StatusCompleted && URLIdentity(tasks[i].URL) == key {
			idx = i
			break
		}
	}
	if idx < 0 {
		for i := range tasks {
			if tasks[i].Status == StatusCompleted && URLIdentity(tasks[i].URL) == key {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		return AdoptResult{}, false
	}
	t := &tasks[idx]
	t.URL = url
	if cookies != "" {
		t.Cookies = cookies
	}
	if referer != "" {
		t.Referer = referer
	}
	if ua != "" {
		t.UserAgent = ua
	}
	requeue := func() AdoptResult {
		t.Status = StatusQueued
		t.Error = ""
		t.StartedAt = nil
		t.FinishedAt = nil
		return AdoptResult{AdoptRequeued, t.Filename}
	}
	switch t.Status {
	case StatusPaused, StatusFailed, StatusCancelled:
		return requeue(), true
	case StatusCompleted:
		if exists(t.DestPath()) {
			return AdoptResult{AdoptCompleted, t.Filename}, true
		}
		return requeue(), true
	default:
		return AdoptResult{AdoptActive, t.Filename}, true
	}
}

// SafeRelative 校验相对路径：拒绝绝对路径和 ..，避免逃逸到保存目录之外。
func SafeRelative(p string) (string, bool) {
	return safeRelative(p)
}

// safeRelative 校验种子相对路径：拒绝绝对路径和 ..，避免删到保存目录外面。
func safeRelative(p string) (string, bool) {
	if p == "" || filepath.IsAbs(p) || filepath.VolumeName(p) != "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return "", false
	}
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return "", false
		}
	}
	return filepath.FromSlash(p), true
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// FmtSize 格式化字节大小。macOS 用 1000 进制，Windows 用 1024。
func FmtSize(bytes uint64) string {
	base := 1000.0
	if runtime.GOOS == "windows" {
		base = 1024
	}
	kb, mb := base, base*base
	gb, tb := mb*base, mb*base*base
	b := float64(bytes)
	switch {
	case b >= tb:
		return fmt.Sprintf("%.2f TB", b/tb)
	case b >= gb:
		return fmt.Sprintf("%.2f GB", b/gb)
	case b >= mb:
		return fmt.Sprintf("%.1f MB", b/mb)
	case b >= kb:
		return fmt.Sprintf("%.0f KB", b/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func FmtSpeed(bps uint64) string { return FmtSize(bps) + "/s" }

func FmtEta(remaining, bps uint64) string {
	if bps == 0 {
		return "--"
	}
	return FmtDuration(remaining / bps)
}

func FmtDuration(secs uint64) string {
	if secs >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", secs/3600, secs%3600/60, secs%60)
	}
	return fmt.Sprintf("%02d:%02d", secs/60, secs%60)
}

func Truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// SuggestedConnections 根据文件大小建议连接数：小文件少开，大文件吃满上限。
func SuggestedConnections(size uint64, maxConn uint32) uint32 {
	maxConn = min(max(maxConn, 1), 64)
	var want uint32
	switch {
	case size == 0:
		want = min(maxConn, 8)
	case size < 1_000_000:
		want = 1
	case size < 8_000_000:
		want = 4
	case size < 50_000_000:
		want = 8
	default:
		want = maxConn
	}
	return max(min(want, maxConn), 1)
}
