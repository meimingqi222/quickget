package core

// HLS（m3u8）下载：选最高码率，并行拉分片，再按顺序拼接。
// 加密流这一版不解，直接告诉用户。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxHLSWorkersPerTask：HLS 分片很短，过多 worker 只会增加文件句柄和调度开销。
	maxHLSWorkersPerTask = 16
	segmentRetries       = 3
	segmentTimeout       = 90 * time.Second
)

type HLSJob struct {
	URL         string
	Dest        string
	Connections uint32
	UA          string
	Referer     string
	Cookies     string
	Progress    *LiveProgress
	Ctrl        *Control
	Limiter     *DownloadLimiter
	Proxy       string
}

type hlsResume struct {
	MediaURL string   `json:"media_url"`
	Segments []string `json:"segments"`
}

func doneMarker(path string) string { return path + ".done" }

func hlsManifestMatches(path, mediaURL string, segs []string) bool {
	text, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var old hlsResume
	if json.Unmarshal(text, &old) != nil {
		return false
	}
	return old.MediaURL == mediaURL && slices.Equal(old.Segments, segs)
}

func saveHLSManifest(path, mediaURL string, segs []string) error {
	text, err := json.Marshal(hlsResume{MediaURL: mediaURL, Segments: segs})
	if err != nil {
		return err
	}
	return AtomicWrite(path, text)
}

// segmentIsComplete 只认「完成标记里的长度」与磁盘实际长度一致的分片。
func segmentIsComplete(path string) bool {
	text, err := os.ReadFile(doneMarker(path))
	if err != nil {
		return false
	}
	expected, err := strconv.ParseUint(strings.TrimSpace(string(text)), 10, 64)
	if err != nil || expected == 0 {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && uint64(st.Size()) == expected
}

func unsupportedHLSFeatures(text string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MAP:") || strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
			return "暂不支持 HLS 的 EXT-X-MAP/EXT-X-BYTERANGE"
		}
	}
	for _, line := range lines {
		if attrs, ok := strings.CutPrefix(strings.TrimLeft(line, " \t"), "#EXT-X-KEY:"); ok && !strings.Contains(attrs, "METHOD=NONE") {
			return "暂不支持加密 HLS"
		}
	}
	return ""
}

// hlsTempDir 与 Rust Path::with_extension("hls-tmp") 一致：替换最后一个扩展名。
func hlsTempDir(dest string) string {
	return filepath.Join(filepath.Dir(dest), fileStem(dest)+".hls-tmp")
}

func DownloadHLS(job HLSJob) JobOutcome {
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), 0)
	}
	client, err := NewHTTPClient(job.UA, job.Proxy)
	if err != nil {
		return Failed(err.Error())
	}
	permit := AcquireNetworkWorker(job.Ctrl)
	if permit == nil {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), 0)
	}
	text, err := hlsFetchText(client, job.URL, job.Referer, job.Cookies, job.Ctrl)
	if err != nil {
		permit.Release()
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), 0)
		}
		return Failed(err.Error())
	}
	if msg := unsupportedHLSFeatures(text); msg != "" {
		permit.Release()
		return Failed(msg)
	}

	mediaURL := job.URL
	if looksLikeMaster(text) {
		best, ok := pickBestVariant(text, job.URL)
		if !ok {
			permit.Release()
			return Failed("主播放列表中没有可用码率")
		}
		mediaURL = best
	}
	media := text
	if mediaURL != job.URL {
		media, err = hlsFetchText(client, mediaURL, job.Referer, job.Cookies, job.Ctrl)
		if err != nil {
			permit.Release()
			if job.Ctrl.Interrupted() {
				return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), 0)
			}
			return Failed(err.Error())
		}
	}
	permit.Release()
	if msg := unsupportedHLSFeatures(media); msg != "" {
		return Failed(msg)
	}

	segs := parseSegments(media, mediaURL)
	if len(segs) == 0 {
		return Failed("播放列表中没有分片")
	}

	tmpDir := hlsTempDir(job.Dest)
	manifestPath := filepath.Join(tmpDir, "manifest.json")
	if exists(tmpDir) && !hlsManifestMatches(manifestPath, mediaURL, segs) {
		if err := os.RemoveAll(tmpDir); err != nil {
			return Failed(fmt.Sprintf("无法清理旧 HLS 临时目录：%v", err))
		}
	}
	if os.MkdirAll(tmpDir, 0o755) != nil {
		return Failed("无法创建临时目录")
	}
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), uint64(len(segs)))
	}
	if err := saveHLSManifest(manifestPath, mediaURL, segs); err != nil {
		return Failed(fmt.Sprintf("无法保存 HLS 断点信息：%v", err))
	}

	n := int(min(max(job.Connections, 1), maxHLSWorkersPerTask))
	paths := make([]string, len(segs))
	completed := 0
	for i := range segs {
		paths[i] = filepath.Join(tmpDir, fmt.Sprintf("seg-%06d", i))
		if segmentIsComplete(paths[i]) {
			completed++
		}
	}
	job.Progress.SetTotal(uint64(len(segs)))
	job.Progress.SetDownloaded(uint64(completed))

	var (
		errMu    sync.Mutex
		errs     []string
		next     atomic.Int64
		wg       sync.WaitGroup
		firstErr = func() string {
			errMu.Lock()
			defer errMu.Unlock()
			if len(errs) == 0 {
				return ""
			}
			return errs[0]
		}
	)
	remaining := len(segs) - completed
	for range min(n, remaining) {
		// 初始 permit 只覆盖第一个网络请求；后续请求按次获取，避免某个 worker
		// 在退避或本地落盘时长期占住全局网络预算。
		first := AcquireNetworkWorker(job.Ctrl)
		if first == nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(segs) || job.Ctrl.Interrupted() {
					first.Release()
					return
				}
				dest := paths[idx]
				if segmentIsComplete(dest) {
					// 已完成分片已计入初始化进度。
					continue
				}
				// 旧的完成标记绝不能活过一次新的下载尝试。
				_ = os.Remove(doneMarker(dest))
				var lastErr error
				for attempt := 0; attempt <= segmentRetries; attempt++ {
					if job.Ctrl.Interrupted() {
						first.Release()
						return
					}
					p := first
					first = nil
					if p == nil {
						if p = AcquireNetworkWorker(job.Ctrl); p == nil {
							return
						}
					}
					size, err := hlsFetchFile(client, segs[idx], dest, job.Referer, job.Cookies, job.Ctrl, job.Limiter)
					p.Release()
					if err == nil {
						// 标记只在整个分片原子发布后创建；没有标记的文件下次会当作未完成重新下载。
						if err := AtomicWrite(doneMarker(dest), []byte(strconv.FormatUint(size, 10))); err != nil {
							_ = os.Remove(dest)
							lastErr = fmt.Errorf("保存分片完成标记失败：%v", err)
						} else {
							job.Progress.Add(1)
							lastErr = nil
							break
						}
					} else {
						lastErr = err
					}
					if attempt < segmentRetries && WaitInterruptible(job.Ctrl, time.Duration(200*(attempt+1))*time.Millisecond) {
						return
					}
				}
				if lastErr != nil {
					errMu.Lock()
					errs = append(errs, fmt.Sprintf("分片 %d: %v", idx, lastErr))
					errMu.Unlock()
				}
			}
		}()
	}
	wg.Wait()

	interruptOutcome := func() JobOutcome {
		// 暂停保留已完成分片和 manifest，恢复时无需重复下载；取消则清理。
		if job.Ctrl.IsStop() {
			_ = os.RemoveAll(tmpDir)
		}
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), uint64(len(segs)))
	}
	if job.Ctrl.Interrupted() {
		return interruptOutcome()
	}
	if e := firstErr(); e != "" {
		// 失败也保留完整分片，用户重试时只需补齐缺失部分。
		return Failed(e)
	}
	size, err := ConcatFiles(paths, job.Dest, job.Ctrl)
	if errors.Is(err, errInterrupted) {
		return interruptOutcome()
	}
	if err != nil {
		return Failed(err.Error())
	}
	_ = os.RemoveAll(tmpDir)
	job.Progress.SetTotal(size)
	job.Progress.SetDownloaded(size)
	return Completed(size, job.Dest)
}

func hlsFetchText(client *HTTPClient, url, referer, cookies string, ctrl *Control) (string, error) {
	if ctrl.Interrupted() {
		return "", errInterrupted
	}
	resp, err := client.Do(Request{URL: url, Header: attachAuth(nil, referer, cookies), Timeout: segmentTimeout, Ctx: ctrl.Context()})
	if err != nil {
		return "", err
	}
	if !isSuccess(resp.StatusCode) {
		resp.Close()
		return "", fmt.Errorf("HTTP %s", resp.Status)
	}
	text, err := resp.Text()
	if ctrl.Interrupted() {
		return "", errInterrupted
	}
	return text, err
}

func hlsFetchFile(client *HTTPClient, url, dest, referer, cookies string, ctrl *Control, limiter *DownloadLimiter) (uint64, error) {
	if ctrl.Interrupted() {
		return 0, errInterrupted
	}
	resp, err := client.Do(Request{URL: url, Header: attachAuth(nil, referer, cookies), Timeout: segmentTimeout, Ctx: ctrl.Context()})
	if err != nil {
		return 0, err
	}
	defer resp.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HTTP %s", resp.Status)
	}
	expected := resp.ContentLength
	temp, f, err := createTempFile(dest)
	if err != nil {
		return 0, err
	}
	total, err := func() (uint64, error) {
		buf := make([]byte, 64*1024)
		var total uint64
		for {
			allowed := limiter.Acquire(len(buf), ctrl)
			if allowed == 0 {
				return 0, errInterrupted
			}
			n, rerr := resp.Body.Read(buf[:allowed])
			if n > 0 {
				if _, err := f.Write(buf[:n]); err != nil {
					return 0, err
				}
				total += uint64(n)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				return 0, rerr
			}
		}
		if ctrl.Interrupted() {
			return 0, errInterrupted
		}
		if total == 0 {
			return 0, errors.New("空的分片响应")
		}
		if expected >= 0 && uint64(expected) != total {
			return 0, fmt.Errorf("分片长度不符：收到 %d，应为 %d", total, expected)
		}
		if err := f.Sync(); err != nil {
			return 0, err
		}
		return total, nil
	}()
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = AtomicReplace(temp, dest)
	}
	if err != nil {
		_ = os.Remove(temp)
		return 0, err
	}
	return total, nil
}

func looksLikeMaster(text string) bool { return strings.Contains(text, "#EXT-X-STREAM-INF") }

func playlistLines(text string) []string {
	return strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
}

func pickBestVariant(text, base string) (string, bool) {
	var bestURI string
	var bestBW, pendingBW uint64
	for _, line := range playlistLines(text) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "#EXT-X-STREAM-INF:"); ok {
			pendingBW = parseAttrU64(rest, "BANDWIDTH")
		} else if line != "" && !strings.HasPrefix(line, "#") && pendingBW > 0 {
			if bestBW < pendingBW {
				bestBW, bestURI = pendingBW, resolveURL(base, line)
			}
			pendingBW = 0
		}
	}
	return bestURI, bestURI != ""
}

func parseSegments(text, base string) []string {
	var out []string
	for _, line := range playlistLines(text) {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, resolveURL(base, line))
		}
	}
	return out
}

func parseAttrU64(s, key string) uint64 {
	idx := strings.Index(s, key+"=")
	if idx < 0 {
		return 0
	}
	token, _, _ := strings.Cut(s[idx+len(key)+1:], ",")
	n, _ := strconv.ParseUint(strings.TrimSpace(token), 10, 64)
	return n
}

func resolveURL(base, rel string) string {
	if strings.HasPrefix(rel, "http://") || strings.HasPrefix(rel, "https://") {
		return rel
	}
	b, err := url.Parse(base)
	if err != nil {
		return rel
	}
	r, err := url.Parse(rel)
	if err != nil {
		return rel
	}
	return b.ResolveReference(r).String()
}

func DefaultHLSFilename(u string) string {
	name := FilenameFromURL(u)
	if strings.HasSuffix(name, ".m3u8") {
		for strings.HasSuffix(name, ".m3u8") {
			name = strings.TrimSuffix(name, ".m3u8")
		}
		if name == "" {
			name = "stream"
		}
		return name + ".ts"
	}
	if !strings.Contains(name, ".") {
		return name + ".ts"
	}
	return name
}
