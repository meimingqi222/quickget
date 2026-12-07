package main

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/meimingqi222/quickget/internal/core"
)

const maxScanPollBatch = 1000

type cachedBaiduSession struct {
	mu        sync.Mutex
	base      core.ShareEnumResult
	byFsID    map[string]core.ShareEnumItem
	updatedAt time.Time
}

type baiduScanSession struct {
	mu       sync.Mutex
	id       string
	provider string
	rootName string
	shareID  string
	uk       string
	status   string // "scanning" | "completed" | "failed" | "cancelled"
	errMsg   string
	// 验证码挑战材料（仅 status=failed 且 needCaptcha 时有效）。
	needCaptcha  bool
	vcodeStr     string
	captchaImg   string
	captchaKind  string
	captchaStage string
	// bdclnd 是 verify 换来的新鲜 randsk，供上层持久化进凭据库以后免 verify。
	bdclnd    string
	files     []listedBaiduFile
	totalSize uint64
	cancel    context.CancelFunc
	updatedAt time.Time
}

type server struct {
	token         string
	limiter       *core.DownloadLimiter
	downloadRoot  string
	mu            sync.Mutex
	downloads     map[string]*downloadEntry
	notifyCh      chan struct{}
	baiduSessions map[string]*cachedBaiduSession
	baiduScans    map[string]*baiduScanSession
}

type downloadEntry struct {
	task     core.Task
	progress *core.LiveProgress
	control  *core.Control
	result   *downloadResult
}

type downloadResult struct {
	Path  *string `json:"path"`
	Error *string `json:"error"`
}

type downloadView struct {
	ID              string          `json:"id"`
	Status          string          `json:"status"`
	DownloadedBytes uint64          `json:"downloaded_bytes"`
	TotalBytes      uint64          `json:"total_bytes"`
	SpeedBps        uint64          `json:"speed_bps"`
	Result          *downloadResult `json:"result"`
}

type health struct {
	Service string `json:"service"`
	Status  string `json:"status"`
}

type daemonSettings struct {
	DownloadSpeedLimitBps uint64 `json:"download_speed_limit_bps"`
}

// resolvedFile 只给本机上层服务。dlink 与转存路径绝不能转发给浏览器。
type resolvedFile struct {
	Dlink        string  `json:"dlink"`
	Filename     string  `json:"filename"`
	Size         uint64  `json:"size"`
	TransferPath *string `json:"transfer_path"`
	FsID         string  `json:"fs_id,omitempty"`
	RelPath      string  `json:"rel_path,omitempty"`
	ExpiresAt    int64   `json:"expires_at,omitempty"`
}

type listedBaiduFile struct {
	FsID     string `json:"fs_id"`
	Filename string `json:"filename"`
	RelPath  string `json:"rel_path"`
	Size     uint64 `json:"size"`
}

type listBaiduResponse struct {
	SessionID string            `json:"session_id"`
	Provider  string            `json:"provider,omitempty"`
	RootName  string            `json:"root_name"`
	ShareID   string            `json:"share_id"`
	UK        string            `json:"uk"`
	TotalSize uint64            `json:"total_size"`
	Files     []listedBaiduFile `json:"files"`
}

// scanBaiduResponse 供本机上层服务增量拉取异步扫描进度与文件清单，绝不包含 Cookie 或 dlink。
type scanBaiduResponse struct {
	SessionID  string            `json:"session_id"`
	Provider   string            `json:"provider,omitempty"`
	RootName   string            `json:"root_name,omitempty"`
	ShareID    string            `json:"share_id,omitempty"`
	UK         string            `json:"uk,omitempty"`
	Status     string            `json:"status"`
	Error      string            `json:"error,omitempty"`
	TotalFiles int               `json:"total_files"`
	TotalSize  uint64            `json:"total_size"`
	NextOffset int               `json:"next_offset"`
	Files      []listedBaiduFile `json:"files"`
	// NeedCaptcha/VcodeStr/CaptchaImg：扫描被风控要求验证码时携带材料，上层展示收集后重试。
	NeedCaptcha  bool   `json:"need_captcha,omitempty"`
	VcodeStr     string `json:"vcode_str,omitempty"`
	CaptchaImg   string `json:"captcha_img,omitempty"`
	CaptchaKind  string `json:"captcha_kind,omitempty"`
	CaptchaStage string `json:"captcha_stage,omitempty"`
	// BDCLND：verify 换来的 randsk，仅传给 loopback 上层服务用于更新凭据。
	BDCLND string `json:"bdclnd,omitempty"`
}

type providerView struct {
	ID              string `json:"id"`
	DisplayName     string `json:"display_name"`
	SupportsStream  bool   `json:"supports_stream"`
	SupportsBatch   bool   `json:"supports_batch"`
	SupportsCleanup bool   `json:"supports_cleanup"`
}

func newServer(token, downloadRoot string) *server {
	return &server{
		token:         token,
		limiter:       core.NewDownloadLimiter(0),
		downloadRoot:  downloadRoot,
		downloads:     map[string]*downloadEntry{},
		notifyCh:      make(chan struct{}),
		baiduSessions: map[string]*cachedBaiduSession{},
		baiduScans:    map[string]*baiduScanSession{},
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, health{"quickgetd", "ok"})
	})
	mux.HandleFunc("GET /v1/health", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, health{"quickgetd", "ok"})
	}))
	mux.HandleFunc("GET /v1/settings", s.authed(s.getSettings))
	mux.HandleFunc("PUT /v1/settings", s.authed(s.updateSettings))
	// 通用网盘插件接口（自动按 provider 或 share_url 分发到任意内置/外部插件）。
	mux.HandleFunc("GET /v1/netdisk/providers", s.authed(s.listProviders))
	mux.HandleFunc("POST /v1/netdisk/scan", s.authed(func(w http.ResponseWriter, r *http.Request) { s.startNetdiskScan(w, r, "") }))
	mux.HandleFunc("GET /v1/netdisk/scan/{id}", s.authed(s.getBaiduScan))
	mux.HandleFunc("POST /v1/netdisk/scan/{id}/cancel", s.authed(s.cancelBaiduScan))
	mux.HandleFunc("POST /v1/netdisk/list", s.authed(func(w http.ResponseWriter, r *http.Request) { s.listNetdisk(w, r, "") }))
	mux.HandleFunc("POST /v1/netdisk/resolve", s.authed(func(w http.ResponseWriter, r *http.Request) { s.resolveNetdisk(w, r, "") }))
	mux.HandleFunc("POST /v1/netdisk/cleanup", s.authed(func(w http.ResponseWriter, r *http.Request) { s.cleanupNetdisk(w, r, "") }))
	// 兼容旧版 /v1/baidu/* 路由。
	mux.HandleFunc("POST /v1/baidu/scan", s.authed(func(w http.ResponseWriter, r *http.Request) { s.startNetdiskScan(w, r, "baidu") }))
	mux.HandleFunc("GET /v1/baidu/scan/{id}", s.authed(s.getBaiduScan))
	mux.HandleFunc("POST /v1/baidu/scan/{id}/cancel", s.authed(s.cancelBaiduScan))
	mux.HandleFunc("POST /v1/baidu/list", s.authed(func(w http.ResponseWriter, r *http.Request) { s.listNetdisk(w, r, "baidu") }))
	mux.HandleFunc("POST /v1/baidu/resolve", s.authed(func(w http.ResponseWriter, r *http.Request) { s.resolveNetdisk(w, r, "baidu") }))
	mux.HandleFunc("POST /v1/baidu/cleanup", s.authed(func(w http.ResponseWriter, r *http.Request) { s.cleanupNetdisk(w, r, "baidu") }))
	mux.HandleFunc("POST /v1/baidu/captcha/refresh", s.authed(func(w http.ResponseWriter, r *http.Request) { s.refreshNetdiskCaptcha(w, r, "baidu") }))
	mux.HandleFunc("POST /v1/downloads", s.authed(s.createDownload))
	mux.HandleFunc("POST /v1/downloads/batch", s.authed(s.getDownloadsBatch))
	mux.HandleFunc("GET /v1/downloads/wait", s.authed(s.waitDownloads))
	mux.HandleFunc("GET /v1/downloads/{id}", s.authed(s.getDownload))
	mux.HandleFunc("POST /v1/downloads/{id}/cancel", s.authed(s.cancelDownload))
	return mux
}

func (s *server) listProviders(w http.ResponseWriter, _ *http.Request) {
	all := core.ListProviders()
	out := make([]providerView, 0, len(all))
	for _, p := range all {
		_, isStream := p.(core.ShareStreamProvider)
		_, isBatch := p.(core.ShareBatchProvider)
		_, isCleaner := p.(core.ShareTransferCleaner)
		out = append(out, providerView{
			ID:              p.ID(),
			DisplayName:     p.DisplayName(),
			SupportsStream:  isStream,
			SupportsBatch:   isBatch,
			SupportsCleanup: isCleaner,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *server) authed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// authorized 只认大小写精确的 `Bearer <token>`。token 来自本机服务配置，这里不记录它。
func (s *server) authorized(r *http.Request) bool {
	values := r.Header.Values("Authorization")
	if len(values) == 0 {
		return false
	}
	token, ok := strings.CutPrefix(values[0], "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeText(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	// 出口脱敏：错误里可能带客户端 Go http 错误拼出的完整 URL（含 sign 等凭证）。
	_, _ = io.WriteString(w, core.ScrubURLs(msg))
}

// readBody 读取至多 limit 字节的请求体；超限或读取失败返回 false 并写好 400。
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		writeText(w, http.StatusBadRequest, "请求体无效或过大")
		return nil, false
	}
	return body, true
}

type createDownloadInput struct {
	URL          *string `json:"url"`
	Destination  *string `json:"destination"`
	Filename     *string `json:"filename"`
	RelPath      *string `json:"rel_path"`
	Connections  *uint32 `json:"connections"`
	ExpectedSize *uint64 `json:"expected_size,omitempty"`
	UA           *string `json:"ua,omitempty"`
	Referer      *string `json:"referer,omitempty"`
	Cookies      *string `json:"cookies,omitempty"`
	MaxPartSize  *uint64 `json:"max_part_size,omitempty"`
}

func (s *server) createDownload(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r, 16*1024)
	if !ok {
		return
	}
	var input createDownloadInput
	if json.Unmarshal(body, &input) != nil || input.URL == nil || input.Destination == nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	connections := uint32(16)
	if input.Connections != nil {
		connections = *input.Connections
	}
	url := *input.URL
	if core.DetectProtocol(url) != core.ProtocolHTTP || connections == 0 {
		writeText(w, http.StatusBadRequest, "仅支持 HTTP(S)，connections 必须大于 0")
		return
	}
	requestedDest := *input.Destination
	filename := core.FilenameFromURL(url)
	if input.Filename != nil {
		filename = *input.Filename
	}
	if input.RelPath != nil && strings.TrimSpace(*input.RelPath) != "" {
		relDir, relBase, err := splitSafeRelPath(*input.RelPath)
		if err != nil {
			writeText(w, http.StatusBadRequest, err.Error())
			return
		}
		if relDir != "" {
			requestedDest = filepath.Join(requestedDest, relDir)
		}
		filename = relBase
	}
	destination, err := resolveDestination(s.downloadRoot, requestedDest)
	if err != nil {
		writeText(w, http.StatusBadRequest, err.Error())
		return
	}
	// 内核级兜底：目标盘可用空间低于保留线直接拒收（507），
	// 文件级精确校验在引擎拿到文件大小后由 CheckSpaceForPart 完成。
	if err := core.CheckSpace(destination, 0); err != nil {
		writeText(w, http.StatusInsufficientStorage, err.Error())
		return
	}
	if !validFilename(filename) {
		writeText(w, http.StatusBadRequest, "filename 必须是单个文件名")
		return
	}

	// 若已注册网盘插件声明了该直链域的专用 UA / 分片上限（如百度 PCS），自动套用；
	// 也允许上层服务显式传入 ua / max_part_size / referer / cookies 覆盖。
	ua := core.DefaultUA()
	var maxPartSize uint64
	if ruleUA, rulePart, ok := core.MatchDirectURLRule(url); ok {
		if ruleUA != "" {
			ua = ruleUA
		}
		if rulePart > 0 {
			maxPartSize = rulePart
		}
	}
	if input.UA != nil && strings.TrimSpace(*input.UA) != "" {
		ua = strings.TrimSpace(*input.UA)
	}
	if input.MaxPartSize != nil {
		maxPartSize = *input.MaxPartSize
	}

	task := core.NewTask(core.ProtocolHTTP, url, filename, destination, connections, maxPartSize, "")
	if input.ExpectedSize != nil && *input.ExpectedSize > 0 {
		task.Size = *input.ExpectedSize
	}
	if input.Referer != nil && strings.TrimSpace(*input.Referer) != "" {
		task.Referer = strings.TrimSpace(*input.Referer)
	}
	if input.Cookies != nil && strings.TrimSpace(*input.Cookies) != "" {
		task.Cookies = strings.TrimSpace(*input.Cookies)
	}
	entry := &downloadEntry{task: task, progress: core.NewLiveProgress(0, task.Size), control: core.NewControl()}
	// 恢复（暂停后继续）时 .part 里可能已有大量已验证字节：建单即上报，
	// 否则上层轮询会先把进度显示成 0，看起来像"从 1% 重下"。
	// 文件夹任务里每个文件各自建单，因此同样生效。
	if baseline := core.ResumeBaseline(task.PartPath(), task.MetaPath(), task.URL, task.Size, filename); baseline > 0 {
		entry.progress.SetDownloaded(baseline)
	}
	now := time.Now().Unix()
	s.mu.Lock()
	if len(s.downloads) > 512 {
		for id, e := range s.downloads {
			if !e.task.Status.IsActive() && e.task.FinishedAt != nil && now-*e.task.FinishedAt > 1800 {
				delete(s.downloads, id)
			}
		}
	}
	s.downloads[task.ID] = entry
	s.mu.Unlock()

	go s.tickSpeed(entry)
	go s.runDownload(entry, ua)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": task.ID})
}

func (s *server) tickSpeed(entry *downloadEntry) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		entry.progress.TickSpeed(1000)
		s.mu.Lock()
		active := entry.task.Status.IsActive()
		s.mu.Unlock()
		if !active {
			return
		}
	}
}

func (s *server) broadcastDownloadChangeLocked() {
	if s.notifyCh != nil {
		close(s.notifyCh)
	}
	s.notifyCh = make(chan struct{})
}

func (s *server) runDownload(entry *downloadEntry, ua string) {
	s.mu.Lock()
	task := entry.task
	s.mu.Unlock()
	outcome := core.RunTask(&task, ua, entry.progress, entry.control, core.NewLiveMeta(), s.limiter, "")

	s.mu.Lock()
	now := time.Now().Unix()
	entry.task.FinishedAt = &now
	switch outcome.Kind {
	case core.OutcomeCompleted:
		entry.task.Status = core.StatusCompleted
		entry.task.Size = outcome.Size
		path := outcome.Path
		entry.result = &downloadResult{Path: &path}
	case core.OutcomeCancelled, core.OutcomePaused:
		entry.task.Status = core.StatusCancelled
	case core.OutcomeFailed:
		entry.task.Status = core.StatusFailed
		entry.task.Error = outcome.Error
		msg := outcome.Error
		entry.result = &downloadResult{Error: &msg}
	}
	s.broadcastDownloadChangeLocked()
	s.mu.Unlock()
}

func (s *server) getDownload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	entry, ok := s.downloads[r.PathValue("id")]
	if !ok {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	view := viewOf(entry)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

func (s *server) getDownloadsBatch(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r, 64*1024)
	if !ok {
		return
	}
	var input struct {
		IDs []string `json:"ids"`
	}
	if json.Unmarshal(body, &input) != nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	views := make(map[string]downloadView, len(input.IDs))
	s.mu.Lock()
	for _, id := range input.IDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if entry, exists := s.downloads[id]; exists {
			views[id] = viewOf(entry)
		}
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"downloads": views})
}

func (s *server) waitDownloads(w http.ResponseWriter, r *http.Request) {
	rawIDs := strings.TrimSpace(r.URL.Query().Get("ids"))
	var ids []string
	for _, part := range strings.Split(rawIDs, ",") {
		if id := strings.TrimSpace(part); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"downloads": map[string]downloadView{}})
		return
	}
	timeoutMs := 1000
	if rawTimeout := strings.TrimSpace(r.URL.Query().Get("timeout_ms")); rawTimeout != "" {
		if v, err := strconv.Atoi(rawTimeout); err == nil {
			timeoutMs = min(max(v, 10), 5000)
		}
	}
	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()

	collectViews := func() (map[string]downloadView, bool, chan struct{}) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.notifyCh == nil {
			s.notifyCh = make(chan struct{})
		}
		views := make(map[string]downloadView, len(ids))
		anyDone := false
		for _, id := range ids {
			entry, exists := s.downloads[id]
			if !exists {
				anyDone = true
				continue
			}
			views[id] = viewOf(entry)
			if !entry.task.Status.IsActive() {
				anyDone = true
			}
		}
		return views, anyDone, s.notifyCh
	}

	for {
		views, anyDone, ch := collectViews()
		if anyDone {
			writeJSON(w, http.StatusOK, map[string]any{"downloads": views})
			return
		}
		select {
		case <-ch:
		case <-timer.C:
			views, _, _ := collectViews()
			writeJSON(w, http.StatusOK, map[string]any{"downloads": views})
			return
		case <-r.Context().Done():
			return
		}
	}
}

func (s *server) cancelDownload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	entry, ok := s.downloads[r.PathValue("id")]
	if !ok {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if entry.task.Status.IsActive() {
		entry.control.Stop()
		s.broadcastDownloadChangeLocked()
	}
	view := viewOf(entry)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

// viewOf 调用方须持有 s.mu。
func viewOf(entry *downloadEntry) downloadView {
	return downloadView{
		ID:              entry.task.ID,
		Status:          strings.ToLower(entry.task.Status.String()),
		DownloadedBytes: entry.progress.Downloaded(),
		TotalBytes:      entry.progress.Total(),
		SpeedBps:        entry.progress.Speed(),
		Result:          entry.result,
	}
}

func hasParentComponent(p string) bool {
	for _, part := range strings.FieldsFunc(p, isSeparator) {
		if part == ".." {
			return true
		}
	}
	return false
}

func isSeparator(r rune) bool {
	return r == '/' || (runtime.GOOS == "windows" && r == '\\')
}

// resolveDestination 把请求里的目录限制在下载根目录之下。先在建目录前做词法边界检查，
// 解析符号链接后再检查一次，阻止借符号链接逃逸。
func resolveDestination(root, requested string) (string, error) {
	if hasParentComponent(requested) {
		return "", errors.New("destination 不得包含 ..")
	}
	candidate := filepath.Join(root, requested)
	if filepath.IsAbs(requested) || (requested != "" && isSeparator(rune(requested[0]))) {
		candidate = filepath.Clean(requested)
	}
	if !within(candidate, root) {
		return "", errors.New("destination 必须位于 QUICKGETD_DOWNLOAD_DIR 下")
	}
	if os.MkdirAll(candidate, 0o755) != nil {
		return "", errors.New("无法创建 destination")
	}
	canonical, err := canonicalize(candidate)
	if err != nil {
		return "", errors.New("无法解析 destination")
	}
	if !within(canonical, root) {
		return "", errors.New("destination 必须位于 QUICKGETD_DOWNLOAD_DIR 下")
	}
	return canonical, nil
}

func canonicalize(p string) (string, error) {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

// within 按路径分量判断 p 是否等于 root 或位于其下。
func within(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func validFilename(name string) bool {
	if name == "" || name == "." || name == ".." || strings.IndexFunc(name, isSeparator) >= 0 {
		return false
	}
	return filepath.VolumeName(name) == ""
}

// splitSafeRelPath 校验正斜杠相对路径（禁止绝对路径、卷标与 ..），拆分为目录段与文件名。
func splitSafeRelPath(raw string) (dir string, base string, err error) {
	p := strings.TrimSpace(raw)
	if p == "" || filepath.IsAbs(p) || filepath.VolumeName(p) != "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return "", "", errors.New("rel_path 必须是相对路径")
	}
	norm := strings.ReplaceAll(p, `\`, "/")
	parts := strings.Split(norm, "/")
	cleaned := make([]string, 0, len(parts))
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || filepath.VolumeName(seg) != "" {
			return "", "", errors.New("rel_path 包含非法路径分量")
		}
		cleaned = append(cleaned, seg)
	}
	base = cleaned[len(cleaned)-1]
	if len(cleaned) > 1 {
		dir = filepath.Join(cleaned[:len(cleaned)-1]...)
	}
	return dir, base, nil
}

type resolveBaiduItemInput struct {
	FsID     string `json:"fs_id"`
	Filename string `json:"filename,omitempty"`
	RelPath  string `json:"rel_path,omitempty"`
	Size     uint64 `json:"size,omitempty"`
}

type resolveBaiduInput struct {
	Provider    *string                 `json:"provider,omitempty"`
	ShareURL    *string                 `json:"share_url"`
	Cookies     *string                 `json:"cookies"`
	Fids        []string                `json:"fids"`
	Items       []resolveBaiduItemInput `json:"items"`
	Sekey       *string                 `json:"sekey"`
	JSToken     *string                 `json:"js_token"`
	Dir         *string                 `json:"dir"`
	SessionID   *string                 `json:"session_id"`
	ShareID     *string                 `json:"share_id"`
	UK          *string                 `json:"uk"`
	Meta        map[string]string       `json:"meta,omitempty"`
	Vcode       *string                 `json:"vcode,omitempty"`
	VcodeStr    *string                 `json:"vcode_str,omitempty"`
	CaptchaKind *string                 `json:"captcha_kind,omitempty"`
}

// captchaResponse 是网盘要求图形验证码时的 428 响应体；img 已转成 data URI，
// 上层可直接渲染（浏览器 CSP default-src 'self' 下外链图会被拦）。
type captchaResponse struct {
	NeedCaptcha  bool   `json:"need_captcha"`
	VcodeStr     string `json:"vcode_str"`
	CaptchaImg   string `json:"captcha_img"`
	CaptchaKind  string `json:"captcha_kind,omitempty"`
	CaptchaStage string `json:"captcha_stage,omitempty"`
	Error        string `json:"error"`
}

// writeCaptchaChallenge 把 provider 抛出的 *core.CaptchaError 转成 428 + 图片 data URI。
// 返回 false 表示 err 不是验证码挑战，调用方走原错误分支。
func writeCaptchaChallenge(w http.ResponseWriter, err error, shareURL, cookies, stage string) bool {
	var ce *core.CaptchaError
	if !errors.As(err, &ce) {
		return false
	}
	resp := captchaResponse{NeedCaptcha: true, VcodeStr: ce.VcodeStr, CaptchaKind: ce.Kind, CaptchaStage: stage, Error: core.ScrubURLs(ce.Err.Error())}
	// 验证码图片请求同样带上分享会话累计的 Set-Cookie，保持与挑战会话一致。
	if img := fetchImageDataURL(ce.ImgURL, core.MergedShareCookies(shareURL, cookies)); img != "" {
		resp.CaptchaImg = img
	}
	writeJSON(w, http.StatusPreconditionRequired, resp)
	return true
}

// fetchImageDataURL 抓验证码图片并转成 data URI；失败返回空串（上层可降级让用户重试）。
func fetchImageDataURL(u, cookies string) string {
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", core.DefaultUA())
	req.Header.Set("Referer", "https://pan.baidu.com/")
	if cookies != "" {
		req.Header.Set("Cookie", cookies)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || len(body) == 0 {
		return ""
	}
	ctype := resp.Header.Get("Content-Type")
	if !strings.HasPrefix(ctype, "image/") {
		ctype = "image/jpeg"
	}
	return "data:" + ctype + ";base64," + base64.StdEncoding.EncodeToString(body)
}

func (s *server) storeBaiduSession(sess *core.ShareEnumResult) string {
	id := uuid.NewString()
	s.storeBaiduSessionWithID(id, sess)
	return id
}

func (s *server) storeBaiduSessionWithID(id string, sess *core.ShareEnumResult) {
	now := time.Now()
	base := *sess
	base.Files = nil
	byFsID := make(map[string]core.ShareEnumItem, len(sess.Files))
	for _, f := range sess.Files {
		if f.FsID != "" {
			byFsID[f.FsID] = f
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// 顺手清理超过 12 小时未用的过期会话与已完成扫描会话，防止内存累积。
	for k, v := range s.baiduSessions {
		v.mu.Lock()
		expired := now.Sub(v.updatedAt) > 12*time.Hour
		v.mu.Unlock()
		if expired {
			delete(s.baiduSessions, k)
		}
	}
	for k, v := range s.baiduScans {
		v.mu.Lock()
		expired := v.status != "scanning" && now.Sub(v.updatedAt) > 12*time.Hour
		v.mu.Unlock()
		if expired {
			delete(s.baiduScans, k)
		}
	}
	s.baiduSessions[id] = &cachedBaiduSession{
		base:      base,
		byFsID:    byFsID,
		updatedAt: now,
	}
}

func (s *server) addBaiduSessionItems(id string, items []core.ShareEnumItem) {
	if len(items) == 0 {
		return
	}
	s.mu.Lock()
	c, ok := s.baiduSessions[id]
	s.mu.Unlock()
	if !ok {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, it := range items {
		if it.FsID != "" {
			c.byFsID[it.FsID] = it
		}
	}
	c.updatedAt = time.Now()
}

// snapshotBaiduSession 返回独立拷贝的会话凭证（供 BaiduResolveBatch 并发安全调用）
// 以及目标 fs_id 命中的枚举缓存（含 context 通道顺带拿回的直链与路径）。
func (s *server) snapshotBaiduSession(id string, targetFsIDs []string) (*core.ShareEnumResult, map[string]core.ShareEnumItem) {
	if strings.TrimSpace(id) == "" {
		return nil, nil
	}
	s.mu.Lock()
	c, ok := s.baiduSessions[id]
	s.mu.Unlock()
	if !ok {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updatedAt = time.Now()
	sessCopy := c.base
	matched := make(map[string]core.ShareEnumItem, len(targetFsIDs))
	for _, fid := range targetFsIDs {
		if it, found := c.byFsID[fid]; found {
			matched[fid] = it
		}
	}
	return &sessCopy, matched
}

func (s *server) getBaiduScanEntry(id string) *baiduScanSession {
	if strings.TrimSpace(id) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baiduScans[id]
}

func resolveProviderForInput(input resolveBaiduInput, defaultProvider string) (core.ShareProvider, string, bool) {
	pid := strings.TrimSpace(defaultProvider)
	if input.Provider != nil && strings.TrimSpace(*input.Provider) != "" {
		pid = strings.TrimSpace(*input.Provider)
	}
	shareURL := ""
	if input.ShareURL != nil {
		shareURL = *input.ShareURL
	}
	p, ok := core.FindProvider(pid, shareURL)
	if !ok {
		return nil, pid, false
	}
	return p, p.ID(), true
}

// startNetdiskScan 执行 Stage 0 轻量顶层探测（<1s）并立即在后台启动并发流式目录扫描，
// 返回会话 ID 供上层服务通过 GET /v1/netdisk/scan/{id}?offset=N（及 /v1/baidu/scan/{id}）增量拉取实现“边扫边下”。
func (s *server) startNetdiskScan(w http.ResponseWriter, r *http.Request, defaultProvider string) {
	body, ok := readBody(w, r, 64*1024)
	if !ok {
		return
	}
	var input resolveBaiduInput
	if json.Unmarshal(body, &input) != nil || input.ShareURL == nil || input.Cookies == nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	if strings.TrimSpace(*input.ShareURL) == "" || strings.TrimSpace(*input.Cookies) == "" {
		writeText(w, http.StatusBadRequest, "分享链接和登录 Cookie 均不能为空")
		return
	}
	provider, pid, ok := resolveProviderForInput(input, defaultProvider)
	if !ok {
		writeText(w, http.StatusBadGateway, "不支持的网盘分享链接")
		return
	}
	req := core.NetdiskRequest{Provider: pid, ShareURL: *input.ShareURL, Fids: input.Fids, Sekey: input.Sekey}
	if input.JSToken != nil {
		req.JSToken = *input.JSToken
	}
	if input.Dir != nil {
		req.Dir = *input.Dir
	}
	if input.Vcode != nil {
		req.Vcode = *input.Vcode
	}
	if input.VcodeStr != nil {
		req.VcodeStr = *input.VcodeStr
	}
	if input.CaptchaKind != nil {
		req.CaptchaKind = *input.CaptchaKind
	}

	var probed *core.ShareEnumResult
	var err error
	streamProvider, isStream := provider.(core.ShareStreamProvider)
	if isStream {
		probed, err = streamProvider.ProbeRoot(r.Context(), req, *input.Cookies, core.DefaultUA())
	} else if bp, ok := provider.(core.ShareBatchProvider); ok {
		probed, err = bp.Enumerate(r.Context(), req, *input.Cookies, core.DefaultUA(), nil)
		if err == nil && probed != nil && len(probed.Files) == 1 {
			probed.SingleFile = true
		}
	} else {
		files, rerr := provider.Resolve(req, *input.Cookies, core.DefaultUA())
		if rerr != nil {
			err = rerr
		} else {
			items := make([]core.ShareEnumItem, 0, len(files))
			var totalSize uint64
			for i, f := range files {
				fid := f.FsID
				if fid == "" {
					fid = strconv.Itoa(i + 1)
				}
				items = append(items, core.ShareEnumItem{
					FsID:      fid,
					Name:      f.Filename,
					RelPath:   f.EffectiveRelPath(),
					Size:      f.Size,
					Dlink:     f.Dlink,
					ExpiresAt: f.ExpiresAt,
				})
				totalSize += f.Size
			}
			rootName := ""
			if len(files) > 0 {
				rootName = files[0].Filename
			}
			probed = &core.ShareEnumResult{
				Provider:   pid,
				ShareURL:   req.ShareURL,
				RootName:   rootName,
				TotalSize:  totalSize,
				Files:      items,
				SingleFile: len(items) == 1,
			}
		}
	}
	if err != nil {
		if writeCaptchaChallenge(w, err, req.ShareURL, *input.Cookies, core.CaptchaStageScan) {
			return
		}
		writeText(w, http.StatusBadGateway, err.Error())
		return
	}
	if probed.Provider == "" {
		probed.Provider = pid
	}

	sessionID := uuid.NewString()
	s.storeBaiduSessionWithID(sessionID, probed)
	now := time.Now()

	// 单文件快路径，或不支持流式接口的插件已经一次性枚举完成：直接返回 completed 与全部文件。
	if probed.IsSingleFile() || !isStream {
		listed := make([]listedBaiduFile, 0, len(probed.Files))
		var totalSize uint64
		for _, f := range probed.Files {
			listed = append(listed, listedBaiduFile{
				FsID:     f.FsID,
				Filename: f.Name,
				RelPath:  f.RelPath,
				Size:     f.Size,
			})
			totalSize += f.Size
		}
		scan := &baiduScanSession{
			id:        sessionID,
			provider:  pid,
			rootName:  probed.RootName,
			shareID:   probed.ShareID,
			uk:        probed.UK,
			status:    "completed",
			bdclnd:    probed.Extra["bdclnd"],
			files:     listed,
			totalSize: totalSize,
			updatedAt: now,
		}
		s.mu.Lock()
		s.baiduScans[sessionID] = scan
		s.mu.Unlock()
		writeJSON(w, http.StatusAccepted, scanBaiduResponse{
			SessionID:  sessionID,
			Provider:   pid,
			RootName:   probed.RootName,
			ShareID:    probed.ShareID,
			UK:         probed.UK,
			Status:     "completed",
			BDCLND:     probed.Extra["bdclnd"],
			TotalFiles: len(listed),
			TotalSize:  totalSize,
			NextOffset: len(listed),
			Files:      listed,
		})
		return
	}

	scanCtx, cancel := context.WithCancel(context.Background())
	scan := &baiduScanSession{
		id:        sessionID,
		provider:  pid,
		rootName:  probed.RootName,
		shareID:   probed.ShareID,
		uk:        probed.UK,
		status:    "scanning",
		bdclnd:    probed.Extra["bdclnd"],
		cancel:    cancel,
		updatedAt: now,
	}
	s.mu.Lock()
	s.baiduScans[sessionID] = scan
	s.mu.Unlock()

	go func() {
		defer cancel()
		onBatch := func(batch []core.ShareEnumItem) {
			if len(batch) == 0 {
				return
			}
			// 同步写入会话缓存，使随后的 resolve 直接复用枚举阶段拿到的直链。
			s.addBaiduSessionItems(sessionID, batch)
			scan.mu.Lock()
			for _, it := range batch {
				scan.files = append(scan.files, listedBaiduFile{
					FsID:     it.FsID,
					Filename: it.Name,
					RelPath:  it.RelPath,
					Size:     it.Size,
				})
				scan.totalSize += it.Size
			}
			scan.updatedAt = time.Now()
			scan.mu.Unlock()
		}
		err := streamProvider.StreamEnumerate(scanCtx, probed, req, core.DefaultUA(), onBatch, nil)

		scan.mu.Lock()
		scan.updatedAt = time.Now()
		if scan.status != "cancelled" {
			if err != nil {
				if errors.Is(err, context.Canceled) {
					scan.status = "cancelled"
				} else {
					scan.status = "failed"
					var ce *core.CaptchaError
					if errors.As(err, &ce) {
						scan.errMsg = ce.Err.Error()
						scan.needCaptcha = true
						scan.vcodeStr = ce.VcodeStr
						scan.captchaImg = fetchImageDataURL(ce.ImgURL, *input.Cookies)
						scan.captchaKind = ce.Kind
						scan.captchaStage = core.CaptchaStageScan
					} else {
						scan.errMsg = err.Error()
					}
				}
			} else {
				scan.status = "completed"
				if probed.Extra != nil {
					if warn := probed.Extra["scan_warnings"]; warn != "" {
						scan.errMsg = warn
					}
					scan.bdclnd = probed.Extra["bdclnd"]
				}
			}
		}
		scan.mu.Unlock()
	}()

	writeJSON(w, http.StatusAccepted, scanBaiduResponse{
		SessionID:  sessionID,
		Provider:   pid,
		RootName:   probed.RootName,
		ShareID:    probed.ShareID,
		UK:         probed.UK,
		Status:     "scanning",
		BDCLND:     probed.Extra["bdclnd"],
		TotalFiles: 0,
		TotalSize:  0,
		NextOffset: 0,
		Files:      []listedBaiduFile{},
	})
}

func (s *server) getBaiduScan(w http.ResponseWriter, r *http.Request) {
	scan := s.getBaiduScanEntry(r.PathValue("id"))
	if scan == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	offset := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeText(w, http.StatusBadRequest, "offset 必须是非负整数")
			return
		}
		offset = v
	}
	scan.mu.Lock()
	scan.updatedAt = time.Now()
	total := len(scan.files)
	if offset > total {
		offset = total
	}
	end := min(offset+maxScanPollBatch, total)
	chunk := make([]listedBaiduFile, end-offset)
	copy(chunk, scan.files[offset:end])
	resp := scanBaiduResponse{
		SessionID:    scan.id,
		Provider:     scan.provider,
		RootName:     scan.rootName,
		ShareID:      scan.shareID,
		UK:           scan.uk,
		Status:       scan.status,
		Error:        scan.errMsg,
		TotalFiles:   total,
		TotalSize:    scan.totalSize,
		NextOffset:   end,
		Files:        chunk,
		NeedCaptcha:  scan.needCaptcha,
		VcodeStr:     scan.vcodeStr,
		CaptchaImg:   scan.captchaImg,
		CaptchaKind:  scan.captchaKind,
		CaptchaStage: scan.captchaStage,
		BDCLND:       scan.bdclnd,
	}
	scan.mu.Unlock()
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) cancelBaiduScan(w http.ResponseWriter, r *http.Request) {
	scan := s.getBaiduScanEntry(r.PathValue("id"))
	if scan == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	scan.mu.Lock()
	scan.updatedAt = time.Now()
	if scan.status == "scanning" {
		scan.status = "cancelled"
	}
	cancel := scan.cancel
	resp := scanBaiduResponse{
		SessionID:   scan.id,
		Provider:    scan.provider,
		RootName:    scan.rootName,
		ShareID:     scan.shareID,
		UK:          scan.uk,
		Status:      scan.status,
		Error:       scan.errMsg,
		TotalFiles:  len(scan.files),
		TotalSize:   scan.totalSize,
		NextOffset:  len(scan.files),
		Files:       []listedBaiduFile{},
		NeedCaptcha: scan.needCaptcha,
		VcodeStr:    scan.vcodeStr,
		CaptchaImg:  scan.captchaImg,
	}
	scan.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	writeJSON(w, http.StatusOK, resp)
}

// listNetdisk 执行 Stage 1 目录树枚举，仅返回文件清单与会话 ID，绝不返回 Cookie/dlink。
func (s *server) listNetdisk(w http.ResponseWriter, r *http.Request, defaultProvider string) {
	body, ok := readBody(w, r, 64*1024)
	if !ok {
		return
	}
	var input resolveBaiduInput
	if json.Unmarshal(body, &input) != nil || input.ShareURL == nil || input.Cookies == nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	if strings.TrimSpace(*input.ShareURL) == "" || strings.TrimSpace(*input.Cookies) == "" {
		writeText(w, http.StatusBadRequest, "分享链接和登录 Cookie 均不能为空")
		return
	}
	provider, pid, ok := resolveProviderForInput(input, defaultProvider)
	if !ok {
		writeText(w, http.StatusBadGateway, "不支持的网盘分享链接")
		return
	}
	req := core.NetdiskRequest{Provider: pid, ShareURL: *input.ShareURL, Fids: input.Fids, Sekey: input.Sekey}
	if input.JSToken != nil {
		req.JSToken = *input.JSToken
	}
	if input.Dir != nil {
		req.Dir = *input.Dir
	}
	var res *core.ShareEnumResult
	var err error
	if bp, ok := provider.(core.ShareBatchProvider); ok {
		res, err = bp.Enumerate(r.Context(), req, *input.Cookies, core.DefaultUA(), nil)
	} else {
		files, rerr := provider.Resolve(req, *input.Cookies, core.DefaultUA())
		if rerr != nil {
			err = rerr
		} else {
			items := make([]core.ShareEnumItem, 0, len(files))
			var totalSize uint64
			for i, f := range files {
				fid := f.FsID
				if fid == "" {
					fid = strconv.Itoa(i + 1)
				}
				items = append(items, core.ShareEnumItem{
					FsID:      fid,
					Name:      f.Filename,
					RelPath:   f.EffectiveRelPath(),
					Size:      f.Size,
					Dlink:     f.Dlink,
					ExpiresAt: f.ExpiresAt,
				})
				totalSize += f.Size
			}
			rootName := ""
			if len(files) > 0 {
				rootName = files[0].Filename
			}
			res = &core.ShareEnumResult{
				Provider:  pid,
				ShareURL:  req.ShareURL,
				RootName:  rootName,
				TotalSize: totalSize,
				Files:     items,
			}
		}
	}
	if err != nil {
		writeText(w, http.StatusBadGateway, err.Error())
		return
	}
	sessionID := s.storeBaiduSession(res)
	out := listBaiduResponse{
		SessionID: sessionID,
		Provider:  pid,
		RootName:  res.RootName,
		ShareID:   res.ShareID,
		UK:        res.UK,
		TotalSize: res.TotalSize,
		Files:     make([]listedBaiduFile, 0, len(res.Files)),
	}
	for _, f := range res.Files {
		out.Files = append(out.Files, listedBaiduFile{
			FsID:     f.FsID,
			Filename: f.Name,
			RelPath:  f.RelPath,
			Size:     f.Size,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// resolveNetdisk 仅供本机上层服务调用。Cookie 永不写日志，也绝不从此 API 返回给浏览器。
// 支持两种模式：
//  1. 传入 session_id 或 meta/share_id+uk+items/fids -> 快速分批换链（跳过目录重扫）；
//  2. 仅传 share_url+cookies -> 自动完整解析并换链（兼容旧调用方）。
func (s *server) resolveNetdisk(w http.ResponseWriter, r *http.Request, defaultProvider string) {
	body, ok := readBody(w, r, 256*1024)
	if !ok {
		return
	}
	var input resolveBaiduInput
	if json.Unmarshal(body, &input) != nil || input.ShareURL == nil || input.Cookies == nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	if strings.TrimSpace(*input.ShareURL) == "" || strings.TrimSpace(*input.Cookies) == "" {
		writeText(w, http.StatusBadRequest, "分享链接和登录 Cookie 均不能为空")
		return
	}
	provider, pid, ok := resolveProviderForInput(input, defaultProvider)
	if !ok {
		writeText(w, http.StatusBadGateway, "不支持的网盘分享链接")
		return
	}
	req := core.NetdiskRequest{Provider: pid, ShareURL: *input.ShareURL, Fids: input.Fids, Sekey: input.Sekey}
	if input.JSToken != nil {
		req.JSToken = *input.JSToken
	}
	if input.Dir != nil {
		req.Dir = *input.Dir
	}
	if input.Vcode != nil {
		req.Vcode = *input.Vcode
	}
	if input.VcodeStr != nil {
		req.VcodeStr = *input.VcodeStr
	}
	if input.CaptchaKind != nil {
		req.CaptchaKind = *input.CaptchaKind
	}

	var files []core.ResolvedFile
	var err error

	// 构建待换链子集（若调用方指定了 items 或 fids）。
	var targetItems []core.ShareEnumItem
	for _, it := range input.Items {
		if strings.TrimSpace(it.FsID) == "" {
			continue
		}
		targetItems = append(targetItems, core.ShareEnumItem{
			FsID:    strings.TrimSpace(it.FsID),
			Name:    it.Filename,
			RelPath: it.RelPath,
			Size:    it.Size,
		})
	}
	if len(targetItems) == 0 && len(input.Fids) > 0 {
		for _, fid := range input.Fids {
			if fid = strings.TrimSpace(fid); fid != "" {
				targetItems = append(targetItems, core.ShareEnumItem{FsID: fid})
			}
		}
	}

	if len(targetItems) > 0 {
		var sess *core.ShareEnumResult
		var byFsID map[string]core.ShareEnumItem
		if input.SessionID != nil {
			targetFsIDs := make([]string, 0, len(targetItems))
			for _, it := range targetItems {
				targetFsIDs = append(targetFsIDs, it.FsID)
			}
			sess, byFsID = s.snapshotBaiduSession(*input.SessionID, targetFsIDs)
		}
		if sess != nil && input.Vcode != nil && *input.Vcode != "" {
			if sess.Extra == nil {
				sess.Extra = map[string]string{}
			}
			sess.Extra["vcode"] = *input.Vcode
			if input.VcodeStr != nil {
				sess.Extra["vcode_str"] = *input.VcodeStr
			}
			if input.CaptchaKind != nil {
				sess.Extra["captcha_kind"] = *input.CaptchaKind
			}
		}
		if sess != nil {
			// 用枚举阶段已缓存的 dlink / rel_path 补充目标项。
			for i := range targetItems {
				if cached, ok := byFsID[targetItems[i].FsID]; ok {
					if targetItems[i].Name == "" {
						targetItems[i].Name = cached.Name
					}
					if targetItems[i].RelPath == "" {
						targetItems[i].RelPath = cached.RelPath
					}
					if targetItems[i].Size == 0 {
						targetItems[i].Size = cached.Size
					}
					if targetItems[i].ServerPath == "" {
						targetItems[i].ServerPath = cached.ServerPath
					}
					targetItems[i].Dlink = cached.Dlink
					targetItems[i].ExpiresAt = cached.ExpiresAt
				}
			}
		} else if sp, ok := provider.(core.ShareStreamProvider); ok {
			meta := make(map[string]string, len(input.Meta)+2)
			for k, v := range input.Meta {
				meta[k] = v
			}
			if input.ShareID != nil && strings.TrimSpace(*input.ShareID) != "" {
				meta["share_id"] = strings.TrimSpace(*input.ShareID)
			}
			if input.UK != nil && strings.TrimSpace(*input.UK) != "" {
				meta["uk"] = strings.TrimSpace(*input.UK)
			}
			sess, err = sp.PrepareSession(r.Context(), req, *input.Cookies, core.DefaultUA(), meta)
			if err == nil && sess != nil {
				if input.SessionID != nil && strings.TrimSpace(*input.SessionID) != "" {
					// 新建的会话带着 verify 换来的 randsk cookie：缓存复用，
					// 本 daemon 生命周期内后续 resolve 直接命中，不再重复 verify。
					s.storeBaiduSessionWithID(*input.SessionID, sess)
				}
				if sess.Extra != nil {
					if bd := strings.TrimSpace(sess.Extra["bdclnd"]); bd != "" {
						// verify 换来的新鲜 randsk 透出给上层持久化进凭据库，
						// 跨重启后凭据 Cookie 自带 BDCLND，verify 整体跳过。
						w.Header().Set("X-Baidu-Bdclnd", bd)
						core.Logf("resolve 透出 bdclnd（randsk 已更新，等待上层持久化）")
					}
				}
			}
		}

		if err == nil {
			if bp, ok := provider.(core.ShareBatchProvider); ok && sess != nil {
				files, err = bp.ResolveBatch(r.Context(), sess, targetItems, core.DefaultUA())
			} else {
				// 命中会话缓存直链直接返回，未命中的走 provider.Resolve。
				var uncachedFids []string
				for _, it := range targetItems {
					if it.Dlink != "" {
						files = append(files, core.ResolvedFile{
							Dlink:     it.Dlink,
							Filename:  it.Name,
							Size:      it.Size,
							FsID:      it.FsID,
							RelPath:   it.RelPath,
							ExpiresAt: it.ExpiresAt,
						})
					} else {
						uncachedFids = append(uncachedFids, it.FsID)
					}
				}
				if len(uncachedFids) > 0 {
					req.Fids = uncachedFids
					var more []core.ResolvedFile
					more, err = provider.Resolve(req, *input.Cookies, core.DefaultUA())
					files = append(files, more...)
				}
			}
		}
	} else {
		files, err = provider.Resolve(req, *input.Cookies, core.DefaultUA())
	}

	if err != nil {
		if writeCaptchaChallenge(w, err, req.ShareURL, *input.Cookies, core.CaptchaStageResolve) {
			return
		}
		writeText(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]resolvedFile, 0, len(files))
	for _, f := range files {
		rf := resolvedFile{
			Dlink:     f.Dlink,
			Filename:  f.Filename,
			Size:      f.Size,
			FsID:      f.FsID,
			RelPath:   f.RelPath,
			ExpiresAt: f.ExpiresAt,
		}
		if f.TransferPath != "" {
			p := f.TransferPath
			rf.TransferPath = &p
		}
		out = append(out, rf)
	}
	writeJSON(w, http.StatusOK, out)
}

// refreshNetdiskCaptcha 为前端"点击刷新验证码"重新取码：百度每次取码都会废弃
// 上一个 vcode，返回的新材料由上层覆盖任务上的旧值。两种 kind（share_verify /
// sharedownload）对应两套不互通的取码接口，由 provider 内部按 kind 分发。
func (s *server) refreshNetdiskCaptcha(w http.ResponseWriter, r *http.Request, defaultProvider string) {
	body, ok := readBody(w, r, 64*1024)
	if !ok {
		return
	}
	var input resolveBaiduInput
	if json.Unmarshal(body, &input) != nil || input.ShareURL == nil || input.Cookies == nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	provider, _, ok := resolveProviderForInput(input, defaultProvider)
	if !ok {
		writeText(w, http.StatusBadGateway, "不支持的网盘分享链接")
		return
	}
	rp, ok := provider.(core.ShareCaptchaRefresher)
	if !ok {
		writeText(w, http.StatusBadGateway, "该网盘不支持刷新验证码")
		return
	}
	kind := ""
	if input.CaptchaKind != nil {
		kind = *input.CaptchaKind
	}
	vcodeStr, imgURL, err := rp.RefreshCaptcha(r.Context(), kind, *input.ShareURL, *input.Cookies, core.DefaultUA())
	if err != nil {
		writeText(w, http.StatusBadGateway, err.Error())
		return
	}
	resp := captchaResponse{NeedCaptcha: true, VcodeStr: vcodeStr, CaptchaKind: kind}
	if img := fetchImageDataURL(imgURL, core.MergedShareCookies(*input.ShareURL, *input.Cookies)); img != "" {
		resp.CaptchaImg = img
	}
	writeJSON(w, http.StatusOK, resp)
}

// cleanupNetdisk 供上层服务在转存兜底批次下载完成后清理网盘临时文件。
func (s *server) cleanupNetdisk(w http.ResponseWriter, r *http.Request, defaultProvider string) {
	body, ok := readBody(w, r, 64*1024)
	if !ok {
		return
	}
	var input struct {
		Provider *string  `json:"provider,omitempty"`
		ShareURL *string  `json:"share_url,omitempty"`
		Cookies  *string  `json:"cookies"`
		Paths    []string `json:"paths"`
	}
	if json.Unmarshal(body, &input) != nil || input.Cookies == nil || len(input.Paths) == 0 {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	pid := strings.TrimSpace(defaultProvider)
	if input.Provider != nil && strings.TrimSpace(*input.Provider) != "" {
		pid = strings.TrimSpace(*input.Provider)
	}
	shareURL := ""
	if input.ShareURL != nil {
		shareURL = strings.TrimSpace(*input.ShareURL)
	}
	if err := core.CleanupProviderTransfers(r.Context(), pid, shareURL, *input.Cookies, input.Paths); err != nil {
		writeText(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleaned": len(input.Paths)})
}

func (s *server) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, daemonSettings{s.limiter.Limit()})
}

func (s *server) updateSettings(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r, 4*1024)
	if !ok {
		return
	}
	var input struct {
		DownloadSpeedLimitBps *uint64 `json:"download_speed_limit_bps"`
	}
	if json.Unmarshal(body, &input) != nil {
		writeText(w, http.StatusBadRequest, "请求 JSON 无效")
		return
	}
	var limit uint64
	if input.DownloadSpeedLimitBps != nil {
		limit = *input.DownloadSpeedLimitBps
	}
	s.limiter.SetLimit(limit)
	writeJSON(w, http.StatusOK, daemonSettings{s.limiter.Limit()})
}
