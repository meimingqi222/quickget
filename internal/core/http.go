package core

// 多连接 HTTP/HTTPS Range 下载。
//
// 先探体积和是否支持分段，能分段就按连接数切开，每个 worker 独立 TCP 拉自己那一段，
// 写到预分配文件的对应偏移。worker 下完自己的段之后会把别人还没读的尾巴切开接着拉，
// 避免收尾只剩一两根管子。不接 gzip。
//
// 探测用 `Range: bytes=0-1`，不用 `0-0`。部分 nginx（地理空间数据云的下载节点就是）
// 把 `0-0` 当成非法范围直接 404，浏览器正常 GET 却能下。`0-1` 在这些机器上返回 206。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	httpBuf     = 256 * 1024
	httpRetries = 8
	// rangeTimeout 是单个 Range 窗口的最大传输时间，超时后从已写偏移重试。
	rangeTimeout = 90 * time.Second
	// maxHTTPWorkersPerTask：单任务超过这个并发度通常只会增加 TLS、goroutine 和磁盘竞争。
	maxHTTPWorkersPerTask = 16
	// httpWindow 是单次 Range 窗口。窗口小，空闲连接才能及时把尾巴切开。
	httpWindow = 4 * 1024 * 1024
	// minSteal：尾部只剩一个慢连接时仍要能拆分给空闲 worker。256 KiB 足以摊薄一次
	// Range 请求开销，同时避免最后 10% 因为阈值过高而退化成单连接。
	minSteal = 256 * 1024
	// resumeSaveInterval 节流续传元数据写盘。
	resumeSaveInterval = time.Second
	// smallFileFastThreshold 以下的已知大小文件走单次 GET 快路径，跳过 Range 探测与断点元数据写盘。
	smallFileFastThreshold = 4 * 1024 * 1024
)

var httpBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, httpBuf)
		return &b
	},
}

func acquireHTTPBuf() *[]byte {
	return httpBufPool.Get().(*[]byte)
}

func releaseHTTPBuf(bp *[]byte) {
	if bp != nil {
		httpBufPool.Put(bp)
	}
}

type PartMeta struct {
	Start uint64 `json:"start"`
	End   uint64 `json:"end"`
	Done  uint64 `json:"done"`
}

type ResumeMeta struct {
	URL   string     `json:"url"`
	Size  uint64     `json:"size"`
	ETag  string     `json:"etag,omitempty"`
	Parts []PartMeta `json:"parts"`
}

type HTTPJob struct {
	URL      string
	Dest     string
	Part     string
	MetaPath string
	// Connections 是本任务的最大连接数。
	Connections uint32
	UA          string
	Referer     string
	Cookies     string
	Progress    *LiveProgress
	Ctrl        *Control
	// MaxPartSize 是单个 Range 请求的最大字节数，0 表示按连接数切分。
	// 百度 PCS 直链对单次 Range > 4MB 回 31326 风控，必须限制每片大小。
	// 分片数可能超过 worker 数，worker 完成自己的片后从池里取新片。
	MaxPartSize uint64
	Limiter     *DownloadLimiter
	Proxy       string
	// ExpectedSize 是上层已知的文件精确体积（0 表示未知）；小文件可据此走快路径。
	ExpectedSize uint64
	// SkipDiskCheck 由批量任务统一做磁盘空间校验时置 true，避免每个小文件重复系统调用。
	SkipDiskCheck bool
	// FastFinalize 在批量小文件场景跳过 WRITE_THROUGH 强制刷盘。
	FastFinalize bool
	// PreserveDestName 置 true 时保留调用方给定的文件名，不被 Content-Disposition 覆盖。
	PreserveDestName bool
}

func DownloadHTTP(job HTTPJob) JobOutcome {
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.Progress.Total())
	}
	client, err := NewStatelessHTTPClient(job.UA, job.Proxy)
	if err != nil {
		return FailedCause(err)
	}
	if job.ExpectedSize > 0 && job.ExpectedSize <= smallFileFastThreshold && !exists(job.Part) {
		return directSmallDownload(client, &job)
	}
	permit := AcquireNetworkWorker(job.Ctrl)
	if permit == nil {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.Progress.Total())
	}
	info, err := probeRemote(client, job.URL, job.Referer, job.Cookies, job.Ctrl)
	permit.Release()
	if err != nil {
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.Progress.Total())
		}
		return FailedCause(err)
	}

	if info.Filename != "" && !job.PreserveDestName {
		logf("HTTP 文件名: %s", info.Filename)
		if clean := SanitizeFilename(info.Filename); clean != "" {
			job.Dest, job.Part, job.MetaPath = retargetDest(job.Dest, job.Part, job.MetaPath, clean)
		}
	}
	job.Progress.SetTotal(info.Size)
	if info.Size > 0 && info.Ranges {
		return multiRange(client, &job, info)
	}
	return singleStream(client, &job, info)
}

func directSmallDownload(client *HTTPClient, job *HTTPJob) JobOutcome {
	permit := AcquireNetworkWorker(job.Ctrl)
	if permit == nil {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.ExpectedSize)
	}
	defer permit.Release()

	if !job.SkipDiskCheck {
		if err := CheckSpace(filepath.Dir(job.Part), job.ExpectedSize); err != nil {
			return Failed(err.Error())
		}
	}

	bp := acquireHTTPBuf()
	defer releaseHTTPBuf(bp)
	buf := *bp

	var lastOutcome JobOutcome
	for attempt := range 3 {
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.ExpectedSize)
		}
		if attempt > 0 && WaitInterruptible(job.Ctrl, time.Duration(300*attempt)*time.Millisecond) {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.ExpectedSize)
		}
		outcome, retryable := directSmallDownloadOnce(client, job, buf)
		if !retryable || outcome.Kind == OutcomeCompleted {
			return outcome
		}
		lastOutcome = outcome
	}
	if lastOutcome.Kind == 0 && lastOutcome.Error == "" {
		return Failed("下载失败")
	}
	return lastOutcome
}

func directSmallDownloadOnce(client *HTTPClient, job *HTTPJob, buf []byte) (JobOutcome, bool) {
	ctx, stall := context.WithCancel(job.Ctrl.Context())
	defer stall()
	watchdog := time.AfterFunc(rangeTimeout, stall)
	defer watchdog.Stop()

	resp, err := client.Do(Request{URL: job.URL, Header: attachAuth(nil, job.Referer, job.Cookies), Ctx: ctx})
	if err != nil {
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), job.ExpectedSize), false
		}
		if ctx.Err() != nil {
			return FailedCause(context.DeadlineExceeded), true
		}
		return FailedCause(err), isTransientNetworkError(err)
	}
	defer resp.Close()

	code := resp.StatusCode
	if !isSuccess(code) {
		retryable := code >= 500 || code == http.StatusTooManyRequests
		return Failed(fmt.Sprintf("HTTP %d", code)), retryable
	}

	if !job.PreserveDestName {
		if name, ok := FilenameFromDisposition(resp.Header.Get("Content-Disposition")); ok {
			if clean := SanitizeFilename(name); clean != "" {
				job.Dest, job.Part, job.MetaPath = retargetDest(job.Dest, job.Part, job.MetaPath, clean)
			}
		}
	}

	expected := job.ExpectedSize
	if resp.ContentLength > 0 {
		expected = uint64(resp.ContentLength)
	}
	job.Progress.Reset(0)
	job.Progress.SetTotal(expected)

	f, err := os.OpenFile(job.Part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(filepath.Dir(job.Part), 0o755); mkErr != nil {
			return Failed(mkErr.Error()), false
		}
		f, err = os.OpenFile(job.Part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	}
	if err != nil {
		return Failed(err.Error()), false
	}

	var headBuf [4]byte
	headLen := 0
	var written uint64
	for {
		if job.Ctrl.Interrupted() {
			f.Close()
			_ = os.Remove(job.Part)
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), expected), false
		}
		allowed := job.Limiter.Acquire(len(buf), job.Ctrl)
		if allowed == 0 {
			f.Close()
			_ = os.Remove(job.Part)
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), expected), false
		}
		n, rerr := resp.Body.Read(buf[:allowed])
		if n > 0 {
			watchdog.Reset(rangeTimeout)
			if headLen < len(headBuf) {
				cp := min(n, len(headBuf)-headLen)
				copy(headBuf[headLen:], buf[:cp])
				headLen += cp
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				f.Close()
				_ = os.Remove(job.Part)
				return Failed(werr.Error()), false
			}
			written += uint64(n)
			job.Progress.Add(uint64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			_ = os.Remove(job.Part)
			if job.Ctrl.Interrupted() {
				return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), expected), false
			}
			if ctx.Err() != nil {
				return FailedCause(context.DeadlineExceeded), true
			}
			return FailedCause(rerr), isTransientNetworkError(rerr)
		}
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(job.Part)
		return Failed(cerr.Error()), false
	}

	if (resp.ContentLength > 0 && written < uint64(resp.ContentLength)) || written == 0 {
		_ = os.Remove(job.Part)
		return FailedCause(io.ErrUnexpectedEOF), true
	}
	head := headBuf[:headLen]
	destName := filepath.Base(job.Dest)
	if filenameLooksZip(destName) || looksZipLocal(head) {
		if !looksZipLocal(head) {
			_ = os.Remove(job.Part)
			return Failed("文件开头不是 zip（常见原因：分段空洞，预分配的零把开头占了）"), false
		}
		if !zipHasEOCD(job.Part) {
			_ = os.Remove(job.Part)
			return Failed("zip 目录缺失，文件不完整，不会改成成品名"), false
		}
	}
	if isAllZero(head) {
		_ = os.Remove(job.Part)
		return Failed("文件开头全是空字节，不能当完成品"), false
	}
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), written), false
	}
	if err := finalizeJobPart(job); err != nil {
		return Failed(err.Error()), false
	}
	_ = os.Remove(job.MetaPath)
	job.Progress.SetTotal(written)
	job.Progress.SetDownloaded(written)
	return Completed(written, job.Dest), false
}

type RemoteInfo struct {
	FinalURL    string
	Size        uint64
	Ranges      bool
	Filename    string
	ETag        string
	ContentType string
}

// ProbeRemote 探体积与 Range 支持。
func ProbeRemote(client *HTTPClient, url, referer, cookies string) (RemoteInfo, error) {
	return probeRemote(client, url, referer, cookies, nil)
}

// probeRemote 顺序：`GET Range: bytes=0-1` → `HEAD` → 普通 `GET`（只读头就丢掉）。
func probeRemote(client *HTTPClient, url, referer, cookies string, ctrl *Control) (RemoteInfo, error) {
	const timeout = 20 * time.Second
	interrupted := func() bool { return ctrl != nil && ctrl.Interrupted() }
	req := func(method string, h http.Header) Request {
		r := Request{Method: method, URL: url, Header: attachAuth(h, referer, cookies), Timeout: timeout}
		if ctrl != nil {
			r.Ctx = ctrl.Context()
		}
		return r
	}

	var lastErr string
	// 探测阶段给予 3 次瞬时网络重试，避免因本地代理握手延迟、DNS 刷新或 CDN 节点
	// 瞬时连接重置导致任务直接失败。
	for attempt := range 3 {
		if interrupted() {
			return RemoteInfo{}, errInterrupted
		}
		if attempt > 0 && ctrl != nil && WaitInterruptible(ctrl, time.Duration(400*attempt)*time.Millisecond) {
			return RemoteInfo{}, errInterrupted
		} else if attempt > 0 && ctrl == nil {
			time.Sleep(time.Duration(400*attempt) * time.Millisecond)
		}
		resp, err := client.Do(req(http.MethodGet, http.Header{"Range": {"bytes=0-1"}}))
		if err != nil {
			lastErr = err.Error()
			logf("HTTP 探测 Range 第 %d 次网络失败：%s", attempt+1, lastErr)
			continue
		}
		if resp.StatusCode == http.StatusPartialContent {
			resp.DrainAndClose(64)
		} else {
			resp.Close()
		}
		if interrupted() {
			return RemoteInfo{}, errInterrupted
		}
		if resp.StatusCode == http.StatusPartialContent || isSuccess(resp.StatusCode) {
			return infoFromResponse(resp.Response, true), nil
		}
		// 非网络错误（如 403/404 等服务端业务状态），不用重试 Range，继续尝试 HEAD / GET。
		break
	}

	if interrupted() {
		return RemoteInfo{}, errInterrupted
	}
	if resp, err := client.Do(req(http.MethodHead, nil)); err == nil {
		if resp.StatusCode == http.StatusPartialContent {
			resp.DrainAndClose(64)
		} else {
			resp.Close()
		}
		if interrupted() {
			return RemoteInfo{}, errInterrupted
		}
		if isSuccess(resp.StatusCode) {
			return infoFromResponse(resp.Response, false), nil
		}
	} else if interrupted() {
		return RemoteInfo{}, errInterrupted
	}

	if interrupted() {
		return RemoteInfo{}, errInterrupted
	}
	resp, err := client.Do(req(http.MethodGet, nil))
	if err != nil {
		if lastErr != "" {
			return RemoteInfo{}, fmt.Errorf("%w（初次连接错误：%s）", err, lastErr)
		}
		return RemoteInfo{}, err
	}
	resp.Close()
	if interrupted() {
		return RemoteInfo{}, errInterrupted
	}
	if !isSuccess(resp.StatusCode) {
		return RemoteInfo{}, fmt.Errorf("HTTP %s", resp.Status)
	}
	return infoFromResponse(resp.Response, false), nil
}

func isSuccess(code int) bool { return code >= 200 && code < 300 }

func isTransientNetworkError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary())
}

func infoFromResponse(resp *http.Response, rangeRequested bool) RemoteInfo {
	status := resp.StatusCode
	h := resp.Header
	var size uint64
	ranges := status == http.StatusPartialContent
	if total, ok := parseContentRangeTotal(h.Get("Content-Range")); ok {
		size = total
		ranges = true
	}
	if size == 0 && status != http.StatusPartialContent {
		// Range 探测成功时 Content-Length 是这一段的长度，不是整文件。
		if n, err := strconv.ParseUint(h.Get("Content-Length"), 10, 64); err == nil {
			size = n
		}
	}
	if !ranges && h.Get("Accept-Ranges") != "" {
		ranges = strings.Contains(strings.ToLower(h.Get("Accept-Ranges")), "bytes") && size > 0
	}
	// 要了 Range 却拿到 200：服务器忽略了分段，不能当多连接用。
	if rangeRequested && status == http.StatusOK {
		ranges = false
	}
	info := RemoteInfo{
		FinalURL:    resp.Request.URL.String(),
		Size:        size,
		Ranges:      ranges,
		ETag:        h.Get("Etag"),
		ContentType: h.Get("Content-Type"),
	}
	if name, ok := FilenameFromDisposition(h.Get("Content-Disposition")); ok {
		info.Filename = name
	}
	return info
}

// parseContentRangeTotal 解析 `bytes 0-0/12345`；总长未知（`*`）时返回 false。
func parseContentRangeTotal(header string) (uint64, bool) {
	slash := strings.LastIndexByte(header, '/')
	if slash < 0 {
		return 0, false
	}
	total := strings.TrimSpace(header[slash+1:])
	n, err := strconv.ParseUint(total, 10, 64)
	return n, err == nil
}

func splitRanges(size uint64, n uint32) [][2]uint64 {
	parts := min(max(uint64(n), 1), max(size, 1))
	chunk := size / parts
	var out [][2]uint64
	var start uint64
	for i := range parts {
		var extra uint64
		if i == parts-1 {
			extra = size - chunk*parts
		}
		end := satSub(start+chunk+extra, 1)
		end = min(end, satSub(size, 1))
		if start <= end {
			out = append(out, [2]uint64{start, end})
		}
		start = end + 1
	}
	return out
}

// splitRangesCapped 按 cap 上限切分。每片不超过 cap，最后一片可能更小。
func splitRangesCapped(size, limit uint64) [][2]uint64 {
	if size == 0 || limit == 0 {
		return splitRanges(size, 1)
	}
	var out [][2]uint64
	for start := uint64(0); start < size; {
		end := min(start+limit, size) - 1
		out = append(out, [2]uint64{start, end})
		start = end + 1
	}
	return out
}

// initialRanges 初始就切成比 worker 数更多的小任务，而不是只均分一轮大块。
// 这样快连接完成后可立即领取下一块，慢连接不会等到最后 10% 才成为瓶颈。
func initialRanges(size uint64, workers uint32) [][2]uint64 {
	// 每个 worker 约有 4 个可领取任务；大文件相应放大块以控制元数据规模。
	target := max(size/(uint64(max(workers, 1))*4), httpWindow)
	return splitRangesCapped(size, target)
}

func satSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// retargetDest 用 Content-Disposition 的真名改落盘路径；已有 .part 则跟着改名，不断档。
func retargetDest(dest, part, meta, clean string) (string, string, string) {
	if clean == "" || clean == filepath.Base(dest) {
		return dest, part, meta
	}
	dir := filepath.Dir(dest)
	newDest := filepath.Join(dir, clean)
	newPart, newMeta := newDest+".part", newDest+".qg.json"
	if exists(part) {
		// .part 与续传元数据是一组记录：两者都改名成功才切换到新名字，否则保留旧的一对。
		hasMeta := exists(meta)
		canMovePart := newPart == part || !exists(newPart)
		canMoveMeta := !hasMeta || newMeta == meta || !exists(newMeta)
		if canMovePart && canMoveMeta {
			movedPart := newPart == part || os.Rename(part, newPart) == nil
			movedMeta := !hasMeta || newMeta == meta || os.Rename(meta, newMeta) == nil
			if movedPart && movedMeta {
				return newDest, newPart, newMeta
			}
			// 第二步失败时尽力回滚；绝不删除目标位置原有的 .part 或元数据。
			if movedPart && newPart != part && !exists(part) {
				_ = os.Rename(newPart, part)
			}
			if movedMeta && hasMeta && newMeta != meta && !exists(meta) {
				_ = os.Rename(newMeta, meta)
			}
		}
		return dest, part, meta
	}
	_, path := UniquePath(dir, clean)
	return path, path + ".part", path + ".qg.json"
}

// baiduResumeFileKeys 返回该直链可用的候选文件身份键（内容键优先，fid 兜底）。
//
// 稳定性分级（实测 2026-12）：
//   - 路径段 /file/<key> 是文件的内容键：跨 CDN host、跨多次 locatedownload 都不变；
//   - URL 的 fid=<uk>-<appid>-<fs_id> 只在 sharedownload 链路稳定；走「转存 + locatedownload」
//     时每次换链都会生成新的转存副本，fs_id 随之变化，fid 不再稳定；
//   - vuk 是账号身份，避免跨账号同内容误配。
//
// 两个键都保留：内容键能覆盖转存链路，fid 覆盖旧的 sharedownload 直链。
func baiduResumeFileKeys(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return nil
	}
	if !isBaiduCDNHost(strings.ToLower(u.Hostname())) {
		return nil
	}
	vuk := strings.TrimSpace(u.Query().Get("vuk"))
	var keys []string
	if key := baiduPathContentKey(u.Path); key != "" {
		keys = append(keys, "path:"+key+"|"+vuk)
	}
	if fid := strings.TrimSpace(u.Query().Get("fid")); fid != "" {
		keys = append(keys, "fid:"+fid+"|"+vuk)
	}
	return keys
}

// baiduResumeFileKey 返回首个身份键（内容键优先），供日志与判定使用。
func baiduResumeFileKey(raw string) string {
	if keys := baiduResumeFileKeys(raw); len(keys) > 0 {
		return keys[0]
	}
	return ""
}

func isBaiduCDNHost(host string) bool {
	return host == "baidupcs.com" || strings.HasSuffix(host, ".baidupcs.com") ||
		host == "baidu.com" || strings.HasSuffix(host, ".baidu.com")
}

// baiduPathContentKey 从 /file/<key> 里取内容键；不同 CDN 节点这个键不变。
func baiduPathContentKey(p string) string {
	const marker = "/file/"
	i := strings.Index(p, marker)
	if i < 0 {
		return ""
	}
	key := p[i+len(marker):]
	if j := strings.IndexByte(key, '/'); j >= 0 {
		key = key[:j]
	}
	return strings.TrimSpace(key)
}

func sameResumeURL(oldURL, newURL string) bool {
	if URLIdentity(oldURL) == URLIdentity(newURL) {
		return true
	}
	oldKeys, newKeys := baiduResumeFileKeys(oldURL), baiduResumeFileKeys(newURL)
	for _, a := range oldKeys {
		for _, b := range newKeys {
			if a == b {
				return true
			}
		}
	}
	return false
}

// ResumeBaseline 返回 .part 中已验证可续传的字节数。
//
// 供上层在恢复任务时立刻上报进度：否则新建的下载任务会从 0 起报，
// 界面会从 60% 掉回 0%/1%，看起来像从头重下（实际磁盘仍在续传）。
// 文件夹任务里每个文件是独立 job，各自计算、互不影响。
func ResumeBaseline(partPath, metaPath, url string, size uint64, destName string) uint64 {
	if size == 0 || !exists(partPath) {
		return 0
	}
	text, err := os.ReadFile(metaPath)
	if err != nil {
		return 0
	}
	var meta ResumeMeta
	if json.Unmarshal(text, &meta) != nil || meta.Size != size || !sameResumeURL(meta.URL, url) {
		return 0
	}
	expectZip := filenameLooksZip(destName)
	var done uint64
	for i := range meta.Parts {
		p := &meta.Parts[i]
		p.Done = trustedDone(partPath, p.Start, p.Done, expectZip && p.Start == 0)
		done += p.Done
	}
	return done
}

func shortHash(s string) string {
	if s == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:8]
}

func loadResume(path, partPath, url string, size uint64, etag, destName string) (ResumeMeta, bool) {
	if !exists(partPath) {
		logf("HTTP 续传未启用：缺少 .part（%s）", destName)
		return ResumeMeta{}, false
	}
	text, err := os.ReadFile(path)
	if err != nil {
		logf("HTTP 续传未启用：读不到 .qg.json（%s）：%v", destName, err)
		return ResumeMeta{}, false
	}
	var meta ResumeMeta
	if err := json.Unmarshal(text, &meta); err != nil {
		logf("HTTP 续传未启用：.qg.json 解析失败（%s）：%v", destName, err)
		return ResumeMeta{}, false
	}
	if meta.Size != size {
		logf("HTTP 续传拒收：大小不一致（%s）：元数据 %d，新探测 %d", destName, meta.Size, size)
		return ResumeMeta{}, false
	}
	if !sameResumeURL(meta.URL, url) {
		oldKey, newKey := baiduResumeFileKey(meta.URL), baiduResumeFileKey(url)
		logf("HTTP 续传拒收：URL 身份不一致（%s）：旧 %s，新 %s，fid匹配=%v（旧fid=%s 新fid=%s）",
			destName, SafeURL(meta.URL), SafeURL(url), oldKey != "" && oldKey == newKey, shortHash(oldKey), shortHash(newKey))
		return ResumeMeta{}, false
	}
	if etag != "" && meta.ETag != "" && etag != meta.ETag {
		// 转存链路每次换链都是新副本，不同 CDN 节点的 ETag 也可能不同；内容键已对齐时
		// 只记录不拒收，否则暂停/恢复会整段重下。内容键缺失时仍按原规则拒收。
		oldKey, newKey := baiduResumeFileKey(meta.URL), baiduResumeFileKey(url)
		if strings.HasPrefix(oldKey, "path:") && oldKey == newKey {
			logf("HTTP 续传：ETag 不一致但内容键匹配，按同一文件续传（%s）：旧etag=%s 新etag=%s",
				destName, shortHash(meta.ETag), shortHash(etag))
		} else {
			logf("HTTP 续传拒收：ETag 不一致（%s）：旧etag=%s 新etag=%s", destName, shortHash(meta.ETag), shortHash(etag))
			return ResumeMeta{}, false
		}
	}
	expectZip := filenameLooksZip(destName)
	var done uint64
	for i := range meta.Parts {
		p := &meta.Parts[i]
		p.Done = trustedDone(partPath, p.Start, p.Done, expectZip && p.Start == 0)
		done += p.Done
	}
	logf("HTTP 续传启用：%s，已验证 %.1f MiB / %.1f MiB（%d 个分片）",
		destName, float64(done)/(1<<20), float64(size)/(1<<20), len(meta.Parts))
	return meta, true
}

// resumeWriter 串行化多个 range worker 对续传元数据的更新，并用临时文件 + rename
// 避免写出截断的 JSON；非强制保存按时间节流，防止大量小 Range 把下载拖进元数据 I/O。
type resumeWriter struct {
	path     string
	mu       sync.Mutex
	lastSave time.Time
	saving   bool
}

// saveWith 只在间隔已过（或 force）时构建并写盘；被节流的调用不会快照也不会序列化。
func (w *resumeWriter) saveWith(force bool, build func() ResumeMeta) bool {
	w.mu.Lock()
	if w.saving || (!force && !w.lastSave.IsZero() && time.Since(w.lastSave) < resumeSaveInterval) {
		w.mu.Unlock()
		return false
	}
	w.saving = true
	w.mu.Unlock()

	data, err := json.Marshal(build())
	if err == nil {
		err = AtomicWrite(w.path, data)
	}

	w.mu.Lock()
	w.saving = false
	if err == nil {
		w.lastSave = time.Now()
	}
	w.mu.Unlock()
	return err == nil
}

type livePart struct {
	start   uint64
	end     atomic.Uint64
	written atomic.Uint64
	busy    atomic.Bool
}

func newLivePart(start, end, written uint64, busy bool) *livePart {
	p := &livePart{start: start}
	p.end.Store(end)
	p.written.Store(written)
	p.busy.Store(busy)
	return p
}

func partLen(start, end uint64) uint64 {
	if end < start {
		return 0
	}
	return end - start + 1
}

func unread(p *livePart) uint64 {
	end := p.end.Load()
	pos := p.start + p.written.Load()
	if pos > end {
		return 0
	}
	return end - pos + 1
}

type partPool struct {
	mu    sync.Mutex
	parts []*livePart
	err   error
}

func (pool *partPool) snapshot() []PartMeta {
	pool.mu.Lock()
	parts := slices.Clone(pool.parts)
	pool.mu.Unlock()
	var out []PartMeta
	for _, p := range parts {
		end := p.end.Load()
		if end < p.start {
			continue
		}
		out = append(out, PartMeta{Start: p.start, End: end, Done: min(p.written.Load(), partLen(p.start, end))})
	}
	slices.SortFunc(out, func(a, b PartMeta) int { return cmpUint(a.Start, b.Start) })
	return out
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// stealFrom 从最大的未读尾巴切开后半段。调用方须持有 pool 锁。
func (pool *partPool) stealFrom() *livePart {
	var best *livePart
	bestRem := uint64(minSteal * 2)
	for _, p := range pool.parts {
		if rem := unread(p); rem > bestRem {
			bestRem, best = rem, p
		}
	}
	if best == nil {
		return nil
	}
	end := best.end.Load()
	pos := best.start + best.written.Load()
	if pos > end {
		return nil
	}
	rem := end - pos + 1
	if rem < minSteal*2 {
		return nil
	}
	stealStart := pos + rem/2
	if stealStart <= pos || stealStart > end {
		return nil
	}
	if !best.end.CompareAndSwap(end, stealStart-1) {
		return nil
	}
	// 切开后再看一次：原 worker 可能已经写过了切点，这时撤销切分。
	if best.start+best.written.Load() >= stealStart {
		best.end.Store(end)
		return nil
	}
	stolen := newLivePart(stealStart, end, 0, true)
	pool.parts = append(pool.parts, stolen)
	return stolen
}

func (pool *partPool) allFinished() bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, p := range pool.parts {
		if unread(p) > 0 {
			return false
		}
	}
	return true
}

func (pool *partPool) takeWork() *livePart {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.err != nil {
		return nil
	}
	for _, p := range pool.parts {
		if unread(p) == 0 {
			continue
		}
		if p.busy.CompareAndSwap(false, true) {
			return p
		}
	}
	return pool.stealFrom()
}

type rangeTarget struct {
	origURL       string
	origCookies   string
	directURL     string
	directCookies string
	useOrig       atomic.Bool
}

func newRangeTarget(job *HTTPJob, finalURL string) *rangeTarget {
	rt := &rangeTarget{
		origURL:     job.URL,
		origCookies: job.Cookies,
	}
	if finalURL != "" && finalURL != job.URL {
		rt.directURL = finalURL
		if finalURLCookieSafe(job.URL, finalURL) {
			rt.directCookies = job.Cookies
		}
	} else {
		rt.useOrig.Store(true)
	}
	return rt
}

func (rt *rangeTarget) current() (targetURL, targetCookies string, usedDirect bool) {
	if !rt.useOrig.Load() && rt.directURL != "" {
		return rt.directURL, rt.directCookies, true
	}
	return rt.origURL, rt.origCookies, false
}

// finalURLCookieSafe 仅在重定向后的主机名与原始地址同主域/子域时允许继续附带 Cookie，
// 防止将网盘身份 Cookie（如 BDUSS）发往第三方 CDN 域（如 *.baidupcs.com）。
func finalURLCookieSafe(origRaw, finalRaw string) bool {
	uo, eo := url.Parse(origRaw)
	uf, ef := url.Parse(finalRaw)
	if eo != nil || ef != nil {
		return false
	}
	oh := strings.ToLower(uo.Hostname())
	fh := strings.ToLower(uf.Hostname())
	if oh == "" || fh == "" {
		return false
	}
	return fh == oh || strings.HasSuffix(fh, "."+oh)
}

func multiRange(client *HTTPClient, job *HTTPJob, info RemoteInfo) JobOutcome {
	n := min(SuggestedConnections(info.Size, job.Connections), maxHTTPWorkersPerTask)
	destName := filepath.Base(job.Dest)
	var parts []PartMeta
	if old, ok := loadResume(job.MetaPath, job.Part, job.URL, info.Size, info.ETag, destName); ok {
		parts = old.Parts
	} else {
		// 分片数始终多于 worker，快连接可以持续领取下一块；网盘源用更小的 MaxPartSize。
		var ranges [][2]uint64
		if job.MaxPartSize > 0 {
			ranges = splitRangesCapped(info.Size, job.MaxPartSize)
		} else {
			ranges = initialRanges(info.Size, n)
		}
		for _, r := range ranges {
			parts = append(parts, PartMeta{Start: r[0], End: r[1]})
		}
	}

	var already uint64
	for _, p := range parts {
		already += p.Done
	}
	job.Progress.Reset(already)

	if !job.SkipDiskCheck {
		if err := CheckSpaceForPart(job.Part, info.Size); err != nil {
			return Failed(err.Error())
		}
	}
	f, err := OpenPart(job.Part)
	if err != nil {
		return Failed(err.Error())
	}
	Preallocate(f, info.Size)
	f.Close()

	if allDone(parts) {
		return finishOK(job, info.Size)
	}

	pool := &partPool{}
	for _, p := range parts {
		pool.parts = append(pool.parts, newLivePart(p.Start, p.End, p.Done, false))
	}
	var unfinished uint32
	for _, p := range pool.parts {
		if unread(p) > 0 {
			unfinished++
		}
	}
	workerN := int(min(n, max(unfinished, 1)))
	var initials []*livePart
	for _, p := range pool.parts {
		if len(initials) >= workerN {
			break
		}
		if unread(p) == 0 {
			continue
		}
		p.busy.Store(true)
		initials = append(initials, p)
	}
	for len(initials) < workerN {
		initials = append(initials, nil)
	}

	target := newRangeTarget(job, info.FinalURL)
	resume := &resumeWriter{path: job.MetaPath}
	persist := func(force bool) {
		resume.saveWith(force, func() ResumeMeta {
			return ResumeMeta{URL: job.URL, Size: info.Size, ETag: info.ETag, Parts: pool.snapshot()}
		})
	}
	var wg sync.WaitGroup
	for _, assigned := range initials {
		// 在启动 goroutine 前取得 permit：全局预算不足时，调用方等待，
		// 而不是先开一批互相阻塞的网络 worker。
		permit := AcquireNetworkWorker(job.Ctrl)
		if permit == nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer permit.Release()
			rangeWorker(client, job, target, assigned, pool, persist)
		}()
	}
	wg.Wait()

	snap := pool.snapshot()
	complete := allDone(snap)
	if !complete {
		resume.saveWith(true, func() ResumeMeta {
			return ResumeMeta{URL: job.URL, Size: info.Size, ETag: info.ETag, Parts: snap}
		})
	}
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
	}
	if complete {
		return finishOK(job, info.Size)
	}
	if pool.err != nil {
		return FailedCause(pool.err)
	}
	return Failed("分段未完成，请重试")
}

func allDone(parts []PartMeta) bool {
	for _, p := range parts {
		if p.Done < partLen(p.Start, p.End) {
			return false
		}
	}
	return true
}

func rangeWorker(client *HTTPClient, job *HTTPJob, target *rangeTarget, assigned *livePart, pool *partPool, persist func(bool)) {
	// 每个 worker 只打开一次 .part 并复用缓冲区；每个 4 MiB Range 都重新 open 文件和
	// 分配缓冲在短 Range/高速 SSD 下开销很明显。
	f, err := OpenPart(job.Part)
	if err != nil {
		pool.recordError(err)
		return
	}
	defer f.Close()
	bp := acquireHTTPBuf()
	defer releaseHTTPBuf(bp)
	buf := *bp
	for {
		if job.Ctrl.Interrupted() {
			return
		}
		part := assigned
		assigned = nil
		if part == nil {
			if part = pool.takeWork(); part == nil {
				return
			}
		}
		err := downloadPart(client, job, target, f, buf, part)
		if err != nil {
			pool.recordError(err)
		}
		part.busy.Store(false)
		// 若全部分片均已完成，跳过中间元数据写盘；仅在尚未完成时节流落盘。
		if !pool.allFinished() {
			persist(false)
		}
		if err != nil {
			return
		}
	}
}

func (pool *partPool) recordError(err error) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.err == nil || (isTransientNetworkError(pool.err) && !isTransientNetworkError(err)) {
		pool.err = err
	}
}

func downloadPart(client *HTTPClient, job *HTTPJob, target *rangeTarget, f *os.File, buf []byte, part *livePart) error {
	attempt := 0
	for unread(part) > 0 {
		if job.Ctrl.Interrupted() {
			return nil
		}
		pos := part.start + part.written.Load()
		end := part.end.Load()
		if pos > end {
			return nil
		}
		windowEnd := min(pos+httpWindow-1, end)
		targetURL, targetCookies, usedDirect := target.current()
		if err := fetchRange(client, job, targetURL, targetCookies, f, buf, pos, windowEnd, part); err != nil {
			if usedDirect {
				// 复用重定向后的直链遇异常时立刻切回原 URL（重新走 302 取新 CDN 节点）重试一次。
				target.useOrig.Store(true)
				continue
			}
			attempt++
			if !isTransientNetworkError(err) || attempt > httpRetries {
				return err
			}
			if WaitInterruptible(job.Ctrl, time.Duration(200*attempt)*time.Millisecond) {
				return nil
			}
			continue
		}
		attempt = 0
	}
	return nil
}

func fetchRange(client *HTTPClient, job *HTTPJob, targetURL, targetCookies string, f *os.File, buf []byte, from, reqEnd uint64, part *livePart) error {
	if from > reqEnd || job.Ctrl.Interrupted() {
		return nil
	}
	resp, err := client.Do(Request{
		URL:     targetURL,
		Header:  attachAuth(http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", from, reqEnd)}}, job.Referer, targetCookies),
		Timeout: rangeTimeout,
		Ctx:     job.Ctrl.Context(),
	})
	if err != nil {
		return err
	}
	defer resp.Close()
	code := resp.StatusCode
	if code == http.StatusOK && from > 0 {
		return errors.New("服务器忽略了 Range")
	}
	if code != http.StatusPartialContent && code != http.StatusOK {
		return fmt.Errorf("HTTP %d", code)
	}
	offset := from
	gotAny := false
	for {
		if job.Ctrl.Interrupted() {
			return nil
		}
		curEnd := part.end.Load()
		if offset > curEnd {
			return nil
		}
		allowed := job.Limiter.Acquire(len(buf), job.Ctrl)
		if allowed == 0 {
			return nil
		}
		n, rerr := resp.Body.Read(buf[:allowed])
		if n > 0 {
			use := uint64(n)
			if offset+use-1 > curEnd {
				use = curEnd + 1 - offset
			}
			if _, err := f.WriteAt(buf[:use], int64(offset)); err != nil {
				return err
			}
			offset += use
			gotAny = true
			part.written.Store(offset - part.start)
			job.Progress.Add(use)
			if use < uint64(n) || offset > reqEnd {
				break
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if job.Ctrl.Interrupted() {
				return nil
			}
			return rerr
		}
	}
	if !gotAny || (offset <= reqEnd && offset <= part.end.Load()) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func singleStream(client *HTTPClient, job *HTTPJob, info RemoteInfo) JobOutcome {
	permit := AcquireNetworkWorker(job.Ctrl)
	if permit == nil {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
	}
	defer permit.Release()
	var resumeFrom uint64
	if st, err := os.Stat(job.Part); err == nil {
		resumeFrom = uint64(st.Size())
	}
	if resumeFrom > 0 {
		job.Progress.Reset(resumeFrom)
	}
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
	}
	h := http.Header{}
	if resumeFrom > 0 && info.Ranges {
		h.Set("Range", fmt.Sprintf("bytes=%d-", resumeFrom))
	}
	// 单流可能持续很久，不设整体时限；改为 rangeTimeout 内没有任何进展就中止，
	// 避免卡死的连接永远占着任务。
	ctx, stall := context.WithCancel(job.Ctrl.Context())
	defer stall()
	watchdog := time.AfterFunc(rangeTimeout, stall)
	defer watchdog.Stop()
	resp, err := client.Do(Request{URL: job.URL, Header: attachAuth(h, job.Referer, job.Cookies), Ctx: ctx})
	if err != nil {
		if job.Ctrl.Interrupted() {
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
		}
		if ctx.Err() != nil {
			return FailedCause(context.DeadlineExceeded)
		}
		return FailedCause(err)
	}
	defer resp.Close()
	code := resp.StatusCode
	if code != http.StatusOK && code != http.StatusPartialContent {
		return Failed(fmt.Sprintf("HTTP %d", code))
	}
	if resumeFrom > 0 && code == http.StatusOK {
		// 服务器忽略了 Range，只能从头来。
		_ = os.Remove(job.Part)
		job.Progress.SetDownloaded(0)
	}
	var offset uint64
	if code == http.StatusPartialContent {
		offset = resumeFrom
	}

	if !job.SkipDiskCheck {
		if err := CheckSpaceForPart(job.Part, info.Size); err != nil {
			return Failed(err.Error())
		}
	}
	f, err := OpenPart(job.Part)
	if err != nil {
		return Failed(err.Error())
	}
	if info.Size > 0 {
		Preallocate(f, info.Size)
	}
	bp := acquireHTTPBuf()
	defer releaseHTTPBuf(bp)
	buf := *bp
	for {
		if job.Ctrl.Interrupted() {
			f.Close()
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
		}
		allowed := job.Limiter.Acquire(len(buf), job.Ctrl)
		if allowed == 0 {
			f.Close()
			return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
		}
		n, rerr := resp.Body.Read(buf[:allowed])
		if n > 0 {
			watchdog.Reset(rangeTimeout)
			if _, err := f.WriteAt(buf[:n], int64(offset)); err != nil {
				f.Close()
				return Failed(err.Error())
			}
			offset += uint64(n)
			job.Progress.Add(uint64(n))
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			if job.Ctrl.Interrupted() {
				return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
			}
			if ctx.Err() != nil {
				return FailedCause(context.DeadlineExceeded)
			}
			return FailedCause(rerr)
		}
	}
	f.Close()
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), info.Size)
	}
	return finishOK(job, max(offset, info.Size))
}

func finalizeJobPart(job *HTTPJob) error {
	if job.FastFinalize {
		return FinalizePartFast(job.Part, job.Dest)
	}
	return FinalizePart(job.Part, job.Dest)
}

func finishOK(job *HTTPJob, size uint64) JobOutcome {
	if err := verifyFinished(job.Part, size, filepath.Base(job.Dest)); err != nil {
		logf("成品校验失败：%v", err)
		return Failed(err.Error())
	}
	if job.Ctrl.Interrupted() {
		return FromInterrupt(job.Ctrl, job.Progress.Downloaded(), size)
	}
	if err := finalizeJobPart(job); err != nil {
		return Failed(err.Error())
	}
	_ = os.Remove(job.MetaPath)
	job.Progress.SetTotal(size)
	job.Progress.SetDownloaded(size)
	return Completed(size, job.Dest)
}
