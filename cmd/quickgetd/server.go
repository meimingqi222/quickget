package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

type server struct {
	token        string
	limiter      *core.DownloadLimiter
	downloadRoot string
	mu           sync.Mutex
	downloads    map[string]*downloadEntry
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
}

func newServer(token, downloadRoot string) *server {
	return &server{
		token:        token,
		limiter:      core.NewDownloadLimiter(0),
		downloadRoot: downloadRoot,
		downloads:    map[string]*downloadEntry{},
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
	mux.HandleFunc("POST /v1/baidu/resolve", s.authed(s.resolveBaidu))
	mux.HandleFunc("POST /v1/downloads", s.authed(s.createDownload))
	mux.HandleFunc("GET /v1/downloads/{id}", s.authed(s.getDownload))
	mux.HandleFunc("POST /v1/downloads/{id}/cancel", s.authed(s.cancelDownload))
	return mux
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
	_, _ = io.WriteString(w, msg)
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
	URL         *string `json:"url"`
	Destination *string `json:"destination"`
	Filename    *string `json:"filename"`
	Connections *uint32 `json:"connections"`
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
	destination, err := resolveDestination(s.downloadRoot, *input.Destination)
	if err != nil {
		writeText(w, http.StatusBadRequest, err.Error())
		return
	}
	filename := core.FilenameFromURL(url)
	if input.Filename != nil {
		filename = *input.Filename
	}
	if !validFilename(filename) {
		writeText(w, http.StatusBadRequest, "filename 必须是单个文件名")
		return
	}

	// 百度 PCS 直链（*.baidupcs.com/file/...?bkt=...）只认安卓客户端 UA，且单次 Range
	// 超过 4MB 会回 31326 风控并降速；其余 URL 用平台默认 UA。
	ua := core.DefaultUA()
	var maxPartSize uint64
	if strings.Contains(url, "baidupcs") {
		ua = core.BaiduPCSUA
		maxPartSize = core.BaiduPCSPartSize
	}

	task := core.NewTask(core.ProtocolHTTP, url, filename, destination, connections, maxPartSize, "")
	entry := &downloadEntry{task: task, progress: core.NewLiveProgress(0, 0), control: core.NewControl()}
	s.mu.Lock()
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

func (s *server) runDownload(entry *downloadEntry, ua string) {
	s.mu.Lock()
	task := entry.task
	s.mu.Unlock()
	outcome := core.RunTask(&task, ua, entry.progress, entry.control, core.NewLiveMeta(), s.limiter, "")

	s.mu.Lock()
	defer s.mu.Unlock()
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
}

func (s *server) getDownload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.downloads[r.PathValue("id")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, viewOf(entry))
}

func (s *server) cancelDownload(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.downloads[r.PathValue("id")]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if entry.task.Status.IsActive() {
		entry.control.Stop()
	}
	writeJSON(w, http.StatusOK, viewOf(entry))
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

type resolveBaiduInput struct {
	ShareURL *string  `json:"share_url"`
	Cookies  *string  `json:"cookies"`
	Fids     []string `json:"fids"`
	Sekey    *string  `json:"sekey"`
	JSToken  *string  `json:"js_token"`
}

// resolveBaidu 仅供本机上层服务调用。Cookie 永不写日志，也绝不从此 API 返回给浏览器。
func (s *server) resolveBaidu(w http.ResponseWriter, r *http.Request) {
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
	provider, ok := core.FindProvider("baidu", *input.ShareURL)
	if !ok {
		writeText(w, http.StatusBadGateway, "不支持的百度分享链接")
		return
	}
	req := core.NetdiskRequest{Provider: "baidu", ShareURL: *input.ShareURL, Fids: input.Fids, Sekey: input.Sekey}
	if input.JSToken != nil {
		req.JSToken = *input.JSToken
	}
	files, err := provider.Resolve(req, *input.Cookies, core.DefaultUA())
	if err != nil {
		writeText(w, http.StatusBadGateway, err.Error())
		return
	}
	out := make([]resolvedFile, 0, len(files))
	for _, f := range files {
		rf := resolvedFile{Dlink: f.Dlink, Filename: f.Filename, Size: f.Size}
		if f.TransferPath != "" {
			p := f.TransferPath
			rf.TransferPath = &p
		}
		out = append(out, rf)
	}
	writeJSON(w, http.StatusOK, out)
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
