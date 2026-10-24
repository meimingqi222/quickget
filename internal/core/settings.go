package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Version 是产品版本，发布构建用 -ldflags "-X .../internal/core.Version=..." 覆盖。
var Version = "0.1.3"

const appDirName = "QuickGet"

// Settings 是用户设置。读不出来就退回默认值，绝不打断启动。
type Settings struct {
	Language Language `json:"language"`
	// SaveDir 是默认保存目录。空则用系统下载文件夹。
	SaveDir string `json:"save_dir"`
	// Connections 是单个任务的最大连接数。
	Connections uint32 `json:"connections"`
	// MaxConcurrent 是同时进行的任务数。
	MaxConcurrent uint32 `json:"max_concurrent"`
	// DownloadLimitBps 是全局下载速度上限，单位 B/s。0 表示不限速。
	DownloadLimitBps uint64 `json:"download_limit_bps"`
	// ProxyURL 是 HTTP 或 SOCKS5 代理地址。空字符串表示直连。
	ProxyURL  string `json:"proxy_url"`
	UserAgent string `json:"user_agent"`
	// WatchClipboard：剪贴板出现新链接时是否提示。
	WatchClipboard   bool    `json:"watch_clipboard"`
	AutoCheckUpdates bool    `json:"auto_check_updates"`
	SkippedUpdate    *string `json:"skipped_update_version"`
	// LastUpdateCheckAt 是上次检查更新的时间戳（秒）。
	LastUpdateCheckAt *int64 `json:"last_update_check_at"`
}

func DefaultSettings() Settings {
	return Settings{
		Language:         DetectSystemLanguage(),
		SaveDir:          DefaultDownloadDir(),
		Connections:      16,
		MaxConcurrent:    3,
		UserAgent:        DefaultUA(),
		WatchClipboard:   true,
		AutoCheckUpdates: true,
	}
}

func DefaultUA() string {
	switch runtime.GOOS {
	case "darwin":
		return "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"
	case "windows":
		return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"
	default:
		return "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36"
	}
}

func homeOrDot() string {
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return "."
}

// AppDir 是设置、任务列表与日志所在目录。
func AppDir() (string, bool) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", false
	}
	return filepath.Join(dir, appDirName), true
}

func SettingsPath() (string, bool) {
	dir, ok := AppDir()
	return filepath.Join(dir, "settings.json"), ok
}

func LoadSettings() Settings {
	path, ok := SettingsPath()
	if !ok {
		return DefaultSettings()
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return DefaultSettings()
	}
	return MergeSettingsJSON(text)
}

// MergeSettingsJSON 在默认值上叠加文件里的字段；坏文件整体退回默认值，未知字段忽略。
func MergeSettingsJSON(text []byte) Settings {
	s := DefaultSettings()
	if json.Unmarshal(text, &s) != nil {
		return DefaultSettings()
	}
	return s
}

func (s Settings) Save() {
	path, ok := SettingsPath()
	if !ok {
		return
	}
	text, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return
	}
	_ = AtomicWrite(path, text)
}

func (s Settings) ConnectionsClamped() uint32   { return min(max(s.Connections, 1), 64) }
func (s Settings) MaxConcurrentClamped() uint32 { return min(max(s.MaxConcurrent, 1), 16) }
func (s Settings) DownloadLimitKiB() uint32     { return uint32(min(s.DownloadLimitBps/1024, 100_000)) }
func (s Settings) Proxy() string                { return strings.TrimSpace(s.ProxyURL) }
