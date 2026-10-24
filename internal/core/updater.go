package core

// 应用自动更新：版本检测、下载校验、安装交接。
// 更新源是 GitHub Releases（meimingqi222/quickget）。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/meimingqi222/quickget/internal/platform"
)

const (
	GithubOwner              = "meimingqi222"
	GithubRepo               = "quickget"
	FirstCheckDelayMS uint64 = 10_000
	CheckIntervalMS   uint64 = 4 * 60 * 60 * 1000
)

type DownloadProgress struct {
	Percent     float32
	Transferred uint64
	Total       *uint64
}

type UpdateOperation uint8

const (
	UpdateCheck UpdateOperation = iota
	UpdateDownload
	UpdateInstall
)

type UpdateStatusKind uint8

const (
	UpdateIdle UpdateStatusKind = iota
	UpdateChecking
	UpdateNotAvailable
	UpdateAvailable
	UpdateDownloading
	UpdateVerifying
	UpdateDownloaded
	UpdateInstalling
	UpdateError
)

type UpdateStatus struct {
	Kind           UpdateStatusKind
	CurrentVersion string
	LatestVersion  string
	ReleaseURL     string
	Notes          string
	AssetName      string
	AssetURL       string
	ChecksumURL    string
	Progress       DownloadProgress
	Payload        string
	Operation      UpdateOperation
	Message        string
}

func (s UpdateStatus) LatestVersionValue() *string {
	switch s.Kind {
	case UpdateAvailable, UpdateDownloading, UpdateVerifying, UpdateDownloaded, UpdateInstalling:
		v := s.LatestVersion
		return &v
	}
	return nil
}

func (s UpdateStatus) WantsAttention() bool {
	switch s.Kind {
	case UpdateAvailable, UpdateDownloading, UpdateVerifying, UpdateDownloaded, UpdateInstalling, UpdateError:
		return true
	}
	return false
}

type GithubRelease struct {
	TagName    string        `json:"tag_name"`
	HTMLURL    string        `json:"html_url"`
	Name       *string       `json:"name"`
	Body       *string       `json:"body"`
	Prerelease bool          `json:"prerelease"`
	Draft      bool          `json:"draft"`
	Assets     []GithubAsset `json:"assets"`
}

type GithubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               uint64 `json:"size"`
}

func NormalizeVersion(v string) string { return strings.TrimLeft(strings.TrimSpace(v), "vV") }

func updaterVersionParts(v string) ([3]uint64, bool) {
	var parts [3]uint64
	s := strings.Split(NormalizeVersion(v), ".")
	parse := func(s string) (uint64, error) {
		return strconv.ParseUint(strings.TrimPrefix(s, "+"), 10, 64)
	}
	major, err := parse(s[0])
	if err != nil {
		return parts, false
	}
	parts[0] = major
	if len(s) > 1 {
		parts[1], _ = parse(s[1])
	}
	if len(s) > 2 {
		end := 0
		for end < len(s[2]) && s[2][end] >= '0' && s[2][end] <= '9' {
			end++
		}
		parts[2], _ = parse(s[2][:end])
	}
	return parts, true
}

func IsVersionNewer(candidate, current string) bool {
	n, a := updaterVersionParts(candidate)
	b, c := updaterVersionParts(current)
	if !a || !c {
		return NormalizeVersion(candidate) != NormalizeVersion(current)
	}
	for i := range n {
		if n[i] != b[i] {
			return n[i] > b[i]
		}
	}
	return false
}

func IsSkipped(latest string, skipped *string) bool {
	return skipped != nil && NormalizeVersion(latest) == NormalizeVersion(*skipped)
}

func LooksLikeDevBuild(exe string) bool { return platform.LooksLikeDevBuild(exe) }

type UpdateTarget uint8

const (
	WindowsX64 UpdateTarget = iota
	MacosUniversal
	MacosAarch64
	MacosX86_64
)

func CurrentTarget() UpdateTarget {
	if runtime.GOOS == "darwin" {
		if runtime.GOARCH == "arm64" {
			return MacosAarch64
		}
		return MacosX86_64
	}
	return WindowsX64
}

func CandidateAssetNames(target UpdateTarget) []string {
	switch target {
	case MacosUniversal:
		return []string{"quickget-macos-universal.zip"}
	case MacosAarch64:
		return []string{"quickget-macos-universal.zip", "quickget-macos-aarch64.zip"}
	case MacosX86_64:
		return []string{"quickget-macos-universal.zip", "quickget-macos-x86_64.zip"}
	default:
		return []string{"quickget-windows-x86_64.zip", "quickget.zip"}
	}
}

func SelectAssetByCandidates(release *GithubRelease, candidates []string) *GithubAsset {
	if release.Draft || release.Prerelease {
		return nil
	}
	for _, name := range candidates {
		for i := range release.Assets {
			if release.Assets[i].Name == name {
				return &release.Assets[i]
			}
		}
	}
	return nil
}

// EvaluateRelease 检查有新版本时产出 Available。
// 校验文件必须作为 <资产名>.sha256 出现在 Release 资产列表里，缺失时检查失败。
func EvaluateRelease(current string, release *GithubRelease, candidates []string) (UpdateStatus, error) {
	s := UpdateStatus{Kind: UpdateNotAvailable, CurrentVersion: current}
	if release.Draft || release.Prerelease || !IsVersionNewer(release.TagName, current) {
		return s, nil
	}
	a := SelectAssetByCandidates(release, candidates)
	if a == nil {
		return UpdateStatus{}, fmt.Errorf("Release 里缺少本平台安装包（候选：%q）", candidates)
	}
	sidecarName := a.Name + ".sha256"
	var sidecarAsset *GithubAsset
	for i := range release.Assets {
		if release.Assets[i].Name == sidecarName {
			sidecarAsset = &release.Assets[i]
			break
		}
	}
	if sidecarAsset == nil {
		return UpdateStatus{}, fmt.Errorf("Release 里缺少校验文件 %s", sidecarName)
	}
	s.Kind = UpdateAvailable
	s.LatestVersion = NormalizeVersion(release.TagName)
	s.ReleaseURL = release.HTMLURL
	if release.Body != nil {
		s.Notes = *release.Body
	}
	s.AssetName = a.Name
	s.AssetURL = a.BrowserDownloadURL
	s.ChecksumURL = sidecarAsset.BrowserDownloadURL
	return s, nil
}

func ParseChecksumSidecar(text string) (string, bool) {
	text = strings.TrimLeft(text, "\ufeff")
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		h := fields[0]
		if len(h) != 64 {
			return "", false
		}
		if _, err := hex.DecodeString(h); err != nil {
			return "", false
		}
		return strings.ToLower(h), true
	}
	return "", false
}

func SHA256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.CopyBuffer(h, f, make([]byte, 64*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyChecksum 校验下载包与 sidecar；摘要不符时删除下载包，避免下次误用损坏文件。
func VerifyChecksum(zipPath, sidecar string) error {
	expected, ok := ParseChecksumSidecar(sidecar)
	if !ok {
		return errors.New("校验文件格式异常")
	}
	actual, err := SHA256File(zipPath)
	if err != nil {
		return fmt.Errorf("计算 SHA-256 失败: %v", err)
	}
	if actual != expected {
		_ = os.Remove(zipPath)
		return fmt.Errorf("SHA-256 校验不匹配（期望 %s，实际 %s）", expected, actual)
	}
	return nil
}

func updaterUserAgent() string { return "QuickGet-Updater/" + Version }

func FetchLatestRelease(timeout time.Duration) (GithubRelease, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", GithubOwner, GithubRepo)
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return GithubRelease{}, fmt.Errorf("构建 HTTP 请求失败: %v", err)
	}
	req.Header.Set("User-Agent", updaterUserAgent())
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return GithubRelease{}, fmt.Errorf("GitHub API 请求失败: %v", err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return GithubRelease{}, fmt.Errorf("GitHub API 返回 HTTP %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return GithubRelease{}, fmt.Errorf("读取 Release 文本失败: %v", err)
	}
	var rel GithubRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return GithubRelease{}, fmt.Errorf("解析 Release JSON 失败: %v", err)
	}
	return rel, nil
}

func FetchUpdateText(url string, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: timeout}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("获取数据失败: %v", err)
	}
	req.Header.Set("User-Agent", updaterUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取数据失败: %v", err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return "", fmt.Errorf("获取数据返回 HTTP %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("读取文本失败: %v", err)
	}
	return string(body), nil
}

func DownloadUpdateToFile(url, dest string, onProgress func(transferred uint64, total *uint64)) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("创建目录失败: %v", err)
	}
	client := &http.Client{Timeout: 300 * time.Second}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("下载更新包失败: %v", err)
	}
	req.Header.Set("User-Agent", updaterUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("下载更新包失败: %v", err)
	}
	defer resp.Body.Close()
	if !isSuccess(resp.StatusCode) {
		return fmt.Errorf("下载返回 HTTP %s", resp.Status)
	}
	var total *uint64
	if resp.ContentLength >= 0 {
		t := uint64(resp.ContentLength)
		total = &t
	}
	f, err := os.Create(dest)
	if err != nil {
		return fmt.Errorf("创建文件失败 %s: %v", dest, err)
	}
	defer f.Close()
	buf := make([]byte, 64*1024)
	var transferred uint64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return fmt.Errorf("写入文件失败: %v", werr)
			}
			transferred += uint64(n)
			if onProgress != nil {
				onProgress(transferred, total)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("读取下载数据失败: %v", rerr)
		}
	}
	return f.Close()
}
