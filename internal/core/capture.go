package core

// 浏览器扩展投递的任务：收件箱 + Native Messaging 宿主注册。
//
// Chrome 每次 sendNativeMessage 都会新拉起一个进程。那个进程不能开 GUI，
// 只把任务写进收件箱；正在跑的 GUI 轮询收件箱入队。这样不会打断当前下载。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/meimingqi222/quickget/internal/platform"
)

const (
	HostName    = "com.quickget.host"
	ExtensionID = "agkijomhcpkgagodkkjknfnocfnalmcc"
)

type CaptureJob struct {
	URL     string `json:"url"`
	Cookies string `json:"cookies,omitempty"`
	Referer string `json:"referer,omitempty"`
	UA      string `json:"ua,omitempty"`
	// Filename 是扩展推断的建议文件名。
	Filename string `json:"filename,omitempty"`
	// DedupeKey 是已解析下载的稳定来源身份，用于同文件去重。
	DedupeKey string `json:"dedupe_key,omitempty"`
	// Netdisk 是网盘分享任务。兼容旧版消息里的 "baidu" 字段。
	Netdisk *NetdiskRequest `json:"netdisk,omitempty"`
	// MaxPartSize 是单个 Range 请求的最大字节数，0 表示不限制。
	MaxPartSize uint64 `json:"max_part_size,omitempty"`
	// CleanupPaths 是下载完成后需清理的网盘路径（转存临时文件）。
	CleanupPaths []string `json:"cleanup_paths,omitempty"`
	// CleanupCookies 是清理转存文件用的网盘 Cookie（含 BDUSS）。
	CleanupCookies string `json:"cleanup_cookies,omitempty"`
}

func (j *CaptureJob) UnmarshalJSON(data []byte) error {
	type plain CaptureJob
	var raw struct {
		plain
		Baidu *NetdiskRequest `json:"baidu"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*j = CaptureJob(raw.plain)
	if j.Netdisk == nil && raw.Baidu != nil {
		j.Netdisk = raw.Baidu
	}
	return nil
}

func InboxDir() (string, bool) {
	dir, ok := AppDir()
	if !ok {
		return "", false
	}
	return filepath.Join(dir, "inbox"), true
}

func EnqueueCapture(job CaptureJob) (string, error) {
	dir, ok := InboxDir()
	if !ok {
		return "", errors.New("找不到配置目录")
	}
	return EnqueueCaptureIn(dir, job)
}

func DrainCaptures() []CaptureJob {
	dir, ok := InboxDir()
	if !ok {
		return nil
	}
	return DrainCapturesIn(dir)
}

func EnqueueCaptureIn(dir string, job CaptureJob) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	name := uuid.NewString() + ".json"
	path := filepath.Join(dir, name)
	tmp := path + ".tmp"
	text, err := json.Marshal(job)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(tmp, text, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return path, nil
}

func DrainCapturesIn(dir string) []CaptureJob {
	lock := lockPath(filepath.Join(dir, ".lock"), true)
	if lock != nil {
		defer lock.Close()
	}
	return drainInUnlocked(dir)
}

func drainInUnlocked(dir string) []CaptureJob {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && filepath.Ext(e.Name()) == ".json" {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(files)
	var jobs []CaptureJob
	for _, path := range files {
		claimed := strings.TrimSuffix(path, ".json") + ".claimed"
		if os.Rename(path, claimed) != nil {
			continue
		}
		text, err := os.ReadFile(claimed)
		_ = os.Remove(claimed)
		if err != nil {
			continue
		}
		var job CaptureJob
		if json.Unmarshal(text, &job) == nil && strings.TrimSpace(job.URL) != "" {
			jobs = append(jobs, job)
		}
	}
	return jobs
}

func NativeHostManifest(exe string) string {
	origin := fmt.Sprintf("chrome-extension://%s/", ExtensionID)
	payload := map[string]any{
		"name":            HostName,
		"description":     "QuickGet native messaging host",
		"path":            SimplifyPath(exe),
		"type":            "stdio",
		"allowed_origins": []string{origin},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

// SimplifyPath 去掉 Windows 规范化路径产生的 \\?\ / \\?\UNC\ 前缀。
func SimplifyPath(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	if rest, ok := strings.CutPrefix(p, `\\?\`); ok {
		return rest
	}
	return p
}

// InstallNativeHost 把 Native Messaging 清单写到各 Chromium 换壳的目录。失败不致命。
func InstallNativeHost() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	text := []byte(NativeHostManifest(exe))
	filename := HostName + ".json"

	if dir, ok := AppDir(); ok {
		_ = os.MkdirAll(dir, 0o755)
		dest := filepath.Join(dir, filename)
		_ = os.WriteFile(dest, text, 0o644)
		platform.RegisterNativeHost(dest)
	}
	for _, dir := range chromiumHostDirs() {
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, filename), text, 0o644)
	}
}

func chromiumHostDirs() []string {
	var out []string
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		app := filepath.Join(home, "Library", "Application Support")
		for _, rel := range []string{
			"Google/Chrome/NativeMessagingHosts",
			"Google/Chrome Beta/NativeMessagingHosts",
			"Google/Chrome Canary/NativeMessagingHosts",
			"Google/Chrome Dev/NativeMessagingHosts",
			"Chromium/NativeMessagingHosts",
			"Microsoft Edge/NativeMessagingHosts",
			"Microsoft Edge Beta/NativeMessagingHosts",
			"Microsoft Edge Canary/NativeMessagingHosts",
			"BraveSoftware/Brave-Browser/NativeMessagingHosts",
			"BraveSoftware/Brave-Browser-Beta/NativeMessagingHosts",
			"BraveSoftware/Brave-Browser-Nightly/NativeMessagingHosts",
			"Vivaldi/NativeMessagingHosts",
			"Arc/User Data/NativeMessagingHosts",
			"com.operasoftware.Opera/NativeMessagingHosts",
			"com.operasoftware.OperaGX/NativeMessagingHosts",
			"CocCoc/NativeMessagingHosts",
			"Yandex/YandexBrowser/NativeMessagingHosts",
		} {
			out = append(out, filepath.Join(app, filepath.FromSlash(rel)))
		}
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			if home, err := os.UserHomeDir(); err == nil {
				local = filepath.Join(home, "AppData", "Local")
			}
		}
		if local != "" {
			for _, rel := range []string{
				`Google\Chrome\User Data\NativeMessagingHosts`,
				`Chromium\User Data\NativeMessagingHosts`,
				`Microsoft\Edge\User Data\NativeMessagingHosts`,
				`BraveSoftware\Brave-Browser\User Data\NativeMessagingHosts`,
				`Vivaldi\User Data\NativeMessagingHosts`,
			} {
				out = append(out, filepath.Join(local, rel))
			}
		}
	default:
		if cfg, err := os.UserConfigDir(); err == nil {
			for _, rel := range []string{
				"google-chrome/NativeMessagingHosts",
				"chromium/NativeMessagingHosts",
				"microsoft-edge/NativeMessagingHosts",
				"BraveSoftware/Brave-Browser/NativeMessagingHosts",
			} {
				out = append(out, filepath.Join(cfg, filepath.FromSlash(rel)))
			}
		}
	}
	return out
}

// GUILock 是进程活着期间持有的 GUI 单实例锁。
type GUILock struct {
	file *os.File
}

func (l *GUILock) Close() {
	if l != nil && l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

const (
	guiSpawnStamp   = "gui.spawn"
	guiSpawnQuietMS = 2500
)

// EnsureGUI 若 GUI 没在跑，把本进程的 GUI 拉起来。正在跑则只投递收件箱。
func EnsureGUI() {
	if GUIAlive() {
		RequestRaise()
		return
	}
	dir, ok := AppDir()
	if !ok {
		return
	}
	stamp := filepath.Join(dir, guiSpawnStamp)
	if spawnStampFresh(stamp, guiSpawnQuietMS) {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(stamp, []byte("1"), 0o644)
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = exec.Command(exe, "--gui").Start()
}

func spawnStampFresh(path string, quietMS int64) bool {
	if quietMS <= 0 {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	d := time.Since(info.ModTime())
	return d >= 0 && d.Milliseconds() < quietMS
}

// RequestRaise 在第二个 GUI 进程抢不到锁时写 .raise，已有 GUI 轮询到就前置窗口。
func RequestRaise() {
	dir, ok := InboxDir()
	if !ok {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".raise"), []byte("1"), 0o644)
}

func TakeRaise() bool {
	dir, ok := InboxDir()
	if !ok {
		return false
	}
	return os.Remove(filepath.Join(dir, ".raise")) == nil
}

func TryAcquireGUILock() *GUILock {
	dir, ok := AppDir()
	if !ok {
		return nil
	}
	_ = os.MkdirAll(dir, 0o755)
	return lockPath(filepath.Join(dir, "gui.lock"), false)
}

func lockPath(path string, blocking bool) *GUILock {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil
	}
	if !platform.LockExclusive(f, blocking) {
		_ = f.Close()
		return nil
	}
	return &GUILock{file: f}
}

func WritePID() {
	dir, ok := AppDir()
	if !ok {
		return
	}
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "gui.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
}

func GUIAlive() bool {
	dir, ok := AppDir()
	if !ok {
		return false
	}
	text, err := os.ReadFile(filepath.Join(dir, "gui.pid"))
	if err != nil {
		return false
	}
	pid, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 32)
	if err != nil {
		return false
	}
	return PIDAlive(uint32(pid))
}

func PIDAlive(pid uint32) bool {
	if pid == 0 {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	expected := filepath.Base(exe)
	if expected == "" || expected == "." {
		return false
	}
	return platform.AliveWithImage(pid, expected)
}
