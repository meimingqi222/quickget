package core

// 外部网盘插件加载器（JSON over stdio / NDJSON 流式协议）。
//
// 无需重新编译 QuickGet 或 quickgetd，只要将插件清单放进 `<AppDir>/plugins/<插件名>/plugin.json`
//（或通过环境变量 QUICKGET_PLUGINS_DIR 指定目录），启动时即可自动发现并注册为标准网盘插件。
//
// 通信协议（跨 Windows / macOS / Linux，任意语言 Go/Python/Node/Rust 均可编写）：
//   - 主程序拉起 manifest.command，向 stdin 写入 1 行 JSON 请求后关闭 stdin；
//   - 普通动作（check_login / resolve / probe / prepare / resolve_batch / cleanup）：
//     插件向 stdout 输出 1 行 JSON 响应：{"ok":true, ...} 或 {"ok":false, "error":"..."}；
//   - 流式枚举（enumerate）：
//     插件按行输出 NDJSON：
//       {"type":"batch","files":[...]}         // 每发现一批文件即吐出，立即驱动“边扫边下”
//       {"type":"progress","dirs_scanned":...} // 可选进度上报
//       {"type":"done","root_name":"..."}      // 枚举结束
//       {"type":"error","error":"..."}         // 枚举失败

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultExternalPluginTimeout = 60 * time.Second
	maxPluginScanLineBytes       = 8 * 1024 * 1024
	maxPluginStderrBytes         = 4 * 1024
)

// ExternalPluginManifest 描述一个外部网盘进程插件（对应 plugin.json）。
type ExternalPluginManifest struct {
	ID            string   `json:"id"`
	DisplayName   string   `json:"display_name"`
	URLPatterns   []string `json:"url_patterns"`
	Command       []string `json:"command"`
	DownloadUA    string   `json:"download_ua,omitempty"`
	MaxPartSize   uint64   `json:"max_part_size,omitempty"`
	CookieDomains []string `json:"cookie_domains,omitempty"`
	// Capabilities 声明插件支持的扩展动作："check_login"、"batch"、"stream"、"cleanup"。
	// 留空时默认仅支持基础 "resolve"。
	Capabilities []string `json:"capabilities,omitempty"`
	TimeoutSecs  int      `json:"timeout_secs,omitempty"`
}

// ExternalPluginsDir 返回默认外部插件目录：优先 QUICKGET_PLUGINS_DIR，否则 <AppDir>/plugins。
func ExternalPluginsDir() (string, bool) {
	if env := strings.TrimSpace(os.Getenv("QUICKGET_PLUGINS_DIR")); env != "" {
		return env, true
	}
	dir, ok := AppDir()
	if !ok {
		return "", false
	}
	return filepath.Join(dir, "plugins"), true
}

// LoadDefaultExternalProviders 扫描默认插件目录并注册所有合法外部网盘插件。
// 目录不存在时静默返回 0；单个插件配置损坏只记录日志，不阻断启动。
func LoadDefaultExternalProviders() int {
	dir, ok := ExternalPluginsDir()
	if !ok {
		return 0
	}
	loaded, errs := LoadExternalProviders(dir)
	for _, err := range errs {
		Logf("加载外部网盘插件警告：%v", err)
	}
	if len(loaded) > 0 {
		Logf("已加载 %d 个外部网盘插件：%s", len(loaded), strings.Join(loaded, ", "))
	}
	return len(loaded)
}

// LoadExternalProviders 扫描 dir 下的 `<subdir>/plugin.json`（及根目录 `*.plugin.json`），
// 校验并注册到全局网盘插件表。
func LoadExternalProviders(dir string) (loadedIDs []string, errs []error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, []error{err}
	}
	for _, entry := range entries {
		var manifestPath string
		if entry.IsDir() {
			candidate := filepath.Join(dir, entry.Name(), "plugin.json")
			if _, serr := os.Stat(candidate); serr == nil {
				manifestPath = candidate
			}
		} else if strings.HasSuffix(strings.ToLower(entry.Name()), ".plugin.json") {
			manifestPath = filepath.Join(dir, entry.Name())
		}
		if manifestPath == "" {
			continue
		}
		p, err := LoadExternalProviderFile(manifestPath)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", manifestPath, err))
			continue
		}
		RegisterProvider(p)
		loadedIDs = append(loadedIDs, p.ID())
	}
	return loadedIDs, errs
}

// LoadExternalProviderFile 从单个 plugin.json 加载并构造外部网盘插件实例。
func LoadExternalProviderFile(manifestPath string) (ShareProvider, error) {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, err
	}
	var m ExternalPluginManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("解析 plugin.json 失败：%w", err)
	}
	return NewExternalProvider(m, filepath.Dir(manifestPath))
}

// NewExternalProvider 根据清单构造支持对应能力接口的外部网盘插件。
func NewExternalProvider(m ExternalPluginManifest, baseDir string) (ShareProvider, error) {
	m.ID = strings.TrimSpace(m.ID)
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	if m.ID == "" {
		return nil, errors.New("插件 id 不能为空")
	}
	if m.DisplayName == "" {
		m.DisplayName = m.ID
	}
	if len(m.URLPatterns) == 0 {
		return nil, errors.New("插件 url_patterns 不能为空")
	}
	if len(m.Command) == 0 || strings.TrimSpace(m.Command[0]) == "" {
		return nil, errors.New("插件 command 不能为空")
	}

	cmdCopy := append([]string(nil), m.Command...)
	// 若首参数是相对路径（含路径分隔符），按 plugin.json 所在目录解析，避免受进程工作目录影响。
	if !filepath.IsAbs(cmdCopy[0]) && (strings.Contains(cmdCopy[0], "/") || strings.Contains(cmdCopy[0], `\`)) {
		cmdCopy[0] = filepath.Clean(filepath.Join(baseDir, cmdCopy[0]))
	}
	m.Command = cmdCopy

	caps := make(map[string]bool, len(m.Capabilities))
	for _, c := range m.Capabilities {
		caps[strings.ToLower(strings.TrimSpace(c))] = true
	}
	if caps["stream"] {
		caps["batch"] = true
	}

	base := &externalProviderBase{
		manifest: m,
		baseDir:  baseDir,
		caps:     caps,
	}

	// 按插件声明的能力精确返回对应接口组合，使上层类型断言准确感知能力边界。
	switch {
	case caps["stream"] && caps["cleanup"]:
		return &externalStreamCleanupProvider{externalStreamProvider{externalBatchProvider{base}}}, nil
	case caps["stream"]:
		return &externalStreamProvider{externalBatchProvider{base}}, nil
	case caps["batch"] && caps["cleanup"]:
		return &externalBatchCleanupProvider{externalBatchProvider{base}}, nil
	case caps["batch"]:
		return &externalBatchProvider{base}, nil
	case caps["cleanup"]:
		return &externalCleanupProvider{base}, nil
	default:
		return base, nil
	}
}

type externalProviderBase struct {
	manifest ExternalPluginManifest
	baseDir  string
	caps     map[string]bool
}

type externalCleanupProvider struct{ *externalProviderBase }
type externalBatchProvider struct{ *externalProviderBase }
type externalBatchCleanupProvider struct{ externalBatchProvider }
type externalStreamProvider struct{ externalBatchProvider }
type externalStreamCleanupProvider struct{ externalStreamProvider }

var (
	_ ShareProvider        = (*externalProviderBase)(nil)
	_ ShareDownloadPolicy  = (*externalProviderBase)(nil)
	_ ShareTransferCleaner = (*externalCleanupProvider)(nil)
	_ ShareBatchProvider   = (*externalBatchProvider)(nil)
	_ ShareTransferCleaner = (*externalBatchCleanupProvider)(nil)
	_ ShareStreamProvider  = (*externalStreamProvider)(nil)
	_ ShareStreamProvider  = (*externalStreamCleanupProvider)(nil)
	_ ShareTransferCleaner = (*externalStreamCleanupProvider)(nil)
)

func (e *externalProviderBase) ID() string          { return e.manifest.ID }
func (e *externalProviderBase) DisplayName() string { return e.manifest.DisplayName }
func (e *externalProviderBase) DownloadUA() string  { return e.manifest.DownloadUA }
func (e *externalProviderBase) MaxPartSize() uint64 { return e.manifest.MaxPartSize }

func (e *externalProviderBase) Matches(rawURL string) bool {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return false
	}
	for _, pat := range e.manifest.URLPatterns {
		if matchWildcardURL(pat, u) {
			return true
		}
	}
	return false
}

func (e *externalProviderBase) DownloadOptions(file ResolvedFile, rawCookies, shareURL, defaultUA string) HTTPDownloadOptions {
	ua := e.manifest.DownloadUA
	if ua == "" {
		ua = defaultUA
	}
	var dlCookies string
	if file.NeedsCookies && strings.TrimSpace(rawCookies) != "" {
		if len(e.manifest.CookieDomains) == 0 || urlMatchesCookieDomains(file.Dlink, e.manifest.CookieDomains) {
			dlCookies = strings.TrimSpace(rawCookies)
		}
	}
	return HTTPDownloadOptions{
		UA:          ua,
		Cookies:     dlCookies,
		Referer:     shareURL,
		MaxPartSize: e.manifest.MaxPartSize,
	}
}

type pluginRequest struct {
	Action  string            `json:"action"`
	Request *NetdiskRequest   `json:"request,omitempty"`
	Cookies string            `json:"cookies,omitempty"`
	UA      string            `json:"ua,omitempty"`
	Session map[string]string `json:"session,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
	Items   []pluginEnumItem  `json:"items,omitempty"`
	Paths   []string          `json:"paths,omitempty"`
}

type pluginEnumItem struct {
	FsID       string `json:"fs_id"`
	Name       string `json:"name"`
	RelPath    string `json:"rel_path"`
	ServerPath string `json:"server_path,omitempty"`
	Size       uint64 `json:"size"`
	MD5        string `json:"md5,omitempty"`
	Dlink      string `json:"dlink,omitempty"`
	ExpiresAt  int64  `json:"expires_at,omitempty"`
}

type pluginResolvedFile struct {
	Dlink        string `json:"dlink"`
	Filename     string `json:"filename"`
	Size         uint64 `json:"size"`
	TransferPath string `json:"transfer_path,omitempty"`
	FsID         string `json:"fs_id,omitempty"`
	RelPath      string `json:"rel_path,omitempty"`
	NeedsCookies bool   `json:"needs_cookies,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
}

type pluginResponse struct {
	OK         bool                 `json:"ok"`
	Error      string               `json:"error,omitempty"`
	LoggedIn   bool                 `json:"logged_in,omitempty"`
	Speed      string               `json:"speed,omitempty"` // "unknown" | "throttled" | "boosted" | "full"
	Label      string               `json:"label,omitempty"`
	RootName   string               `json:"root_name,omitempty"`
	ShareID    string               `json:"share_id,omitempty"`
	UK         string               `json:"uk,omitempty"`
	TotalSize  uint64               `json:"total_size,omitempty"`
	SingleFile bool                 `json:"single_file,omitempty"`
	Meta       map[string]string    `json:"meta,omitempty"`
	Files      []pluginResolvedFile `json:"files,omitempty"`
	Items      []pluginEnumItem     `json:"items,omitempty"`
}

type pluginStreamEvent struct {
	Type        string            `json:"type"`
	OK          *bool             `json:"ok,omitempty"`
	Error       string            `json:"error,omitempty"`
	Files       []pluginEnumItem  `json:"files,omitempty"`
	Items       []pluginEnumItem  `json:"items,omitempty"`
	DirsScanned int               `json:"dirs_scanned,omitempty"`
	FilesFound  int               `json:"files_found,omitempty"`
	TotalBytes  uint64            `json:"total_bytes,omitempty"`
	RootName    string            `json:"root_name,omitempty"`
	TotalSize   uint64            `json:"total_size,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
}

func (e *externalProviderBase) timeout() time.Duration {
	if e.manifest.TimeoutSecs > 0 {
		return time.Duration(e.manifest.TimeoutSecs) * time.Second
	}
	return defaultExternalPluginTimeout
}

func (e *externalProviderBase) execUnary(ctx context.Context, req pluginRequest) (pluginResponse, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, e.timeout())
	defer cancel()

	payload, err := json.Marshal(req)
	if err != nil {
		return pluginResponse{}, err
	}
	payload = append(payload, '\n')

	cmd := exec.CommandContext(callCtx, e.manifest.Command[0], e.manifest.Command[1:]...)
	cmd.Dir = e.baseDir
	cmd.Stdin = bytes.NewReader(payload)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: maxPluginStderrBytes}

	runErr := cmd.Run()
	rawOut := strings.TrimSpace(stdout.String())
	if rawOut == "" {
		if runErr != nil {
			msg := strings.TrimSpace(stderr.String())
			if msg != "" {
				return pluginResponse{}, fmt.Errorf("插件 %s 执行失败：%s", e.manifest.ID, msg)
			}
			return pluginResponse{}, fmt.Errorf("插件 %s 执行失败：%v", e.manifest.ID, runErr)
		}
		return pluginResponse{}, fmt.Errorf("插件 %s 返回空响应", e.manifest.ID)
	}

	var resp pluginResponse
	if err := json.Unmarshal([]byte(rawOut), &resp); err != nil {
		return pluginResponse{}, fmt.Errorf("插件 %s 返回无效 JSON：%w", e.manifest.ID, err)
	}
	if !resp.OK {
		if resp.Error != "" {
			return resp, errors.New(resp.Error)
		}
		return resp, fmt.Errorf("插件 %s 操作 %s 失败", e.manifest.ID, req.Action)
	}
	return resp, nil
}

func (e *externalProviderBase) CheckLogin(cookies, ua string) (AccountInfo, error) {
	if !e.caps["check_login"] {
		return AccountInfo{}, nil
	}
	resp, err := e.execUnary(context.Background(), pluginRequest{
		Action:  "check_login",
		Cookies: cookies,
		UA:      ua,
	})
	if err != nil {
		return AccountInfo{}, err
	}
	return AccountInfo{
		LoggedIn: resp.LoggedIn,
		Speed:    parseSpeedLabel(resp.Speed),
		Label:    resp.Label,
	}, nil
}

func (e *externalProviderBase) Resolve(req NetdiskRequest, cookies, ua string) ([]ResolvedFile, error) {
	resp, err := e.execUnary(context.Background(), pluginRequest{
		Action:  "resolve",
		Request: &req,
		Cookies: cookies,
		UA:      ua,
	})
	if err != nil {
		return nil, err
	}
	return convertPluginResolvedFiles(resp.Files), nil
}

func (e *externalProviderBase) cleanup(ctx context.Context, cookies string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	_, err := e.execUnary(ctx, pluginRequest{
		Action:  "cleanup",
		Cookies: cookies,
		Paths:   paths,
	})
	return err
}

func (e *externalCleanupProvider) CleanupTransfers(ctx context.Context, cookies string, paths []string) error {
	return e.cleanup(ctx, cookies, paths)
}

func (e *externalBatchCleanupProvider) CleanupTransfers(ctx context.Context, cookies string, paths []string) error {
	return e.cleanup(ctx, cookies, paths)
}

func (e *externalStreamCleanupProvider) CleanupTransfers(ctx context.Context, cookies string, paths []string) error {
	return e.cleanup(ctx, cookies, paths)
}

type externalSessionState struct {
	cookies string
}

func externalSessionCookies(sess *ShareEnumResult) string {
	if sess == nil {
		return ""
	}
	if st, ok := sess.State.(externalSessionState); ok {
		return st.cookies
	}
	if st, ok := sess.State.(*externalSessionState); ok && st != nil {
		return st.cookies
	}
	return ""
}

func (e *externalBatchProvider) Enumerate(ctx context.Context, req NetdiskRequest, cookies, ua string, onProgress func(EnumProgress)) (*ShareEnumResult, error) {
	sess := &ShareEnumResult{
		Provider: e.manifest.ID,
		ShareURL: req.ShareURL,
		State:    externalSessionState{cookies: cookies},
	}
	var all []ShareEnumItem
	err := e.streamEnumerate(ctx, sess, req, ua, func(batch []ShareEnumItem) {
		all = append(all, batch...)
	}, onProgress)
	if err != nil {
		return nil, err
	}
	sess.Files = all
	var total uint64
	for _, f := range all {
		total += f.Size
	}
	if sess.TotalSize == 0 {
		sess.TotalSize = total
	}
	if sess.RootName == "" && len(all) > 0 {
		sess.RootName = all[0].Name
	}
	return sess, nil
}

func (e *externalBatchProvider) ResolveBatch(ctx context.Context, sess *ShareEnumResult, items []ShareEnumItem, ua string) ([]ResolvedFile, error) {
	pItems := make([]pluginEnumItem, 0, len(items))
	for _, it := range items {
		pItems = append(pItems, pluginEnumItem{
			FsID:       it.FsID,
			Name:       it.Name,
			RelPath:    it.RelPath,
			ServerPath: it.ServerPath,
			Size:       it.Size,
			MD5:        it.MD5,
			Dlink:      it.Dlink,
			ExpiresAt:  it.ExpiresAt,
		})
	}
	var req *NetdiskRequest
	var cookies string
	var sessHint map[string]string
	if sess != nil {
		r := NetdiskRequest{Provider: e.manifest.ID, ShareURL: sess.ShareURL}
		req = &r
		cookies = externalSessionCookies(sess)
		sessHint = sess.SessionHint()
	}
	resp, err := e.execUnary(ctx, pluginRequest{
		Action:  "resolve_batch",
		Request: req,
		Cookies: cookies,
		UA:      ua,
		Session: sessHint,
		Items:   pItems,
	})
	if err != nil {
		return nil, err
	}
	return convertPluginResolvedFiles(resp.Files), nil
}

func (e *externalStreamProvider) ProbeRoot(ctx context.Context, req NetdiskRequest, cookies, ua string) (*ShareEnumResult, error) {
	resp, err := e.execUnary(ctx, pluginRequest{
		Action:  "probe",
		Request: &req,
		Cookies: cookies,
		UA:      ua,
	})
	if err != nil {
		return nil, err
	}
	items := convertPluginEnumItems(resp.Items)
	if len(items) == 0 && len(resp.Files) > 0 {
		for _, rf := range resp.Files {
			items = append(items, ShareEnumItem{
				FsID:      rf.FsID,
				Name:      rf.Filename,
				RelPath:   firstNonEmpty(rf.RelPath, rf.Filename),
				Size:      rf.Size,
				Dlink:     rf.Dlink,
				ExpiresAt: rf.ExpiresAt,
			})
		}
	}
	return &ShareEnumResult{
		Provider:   e.manifest.ID,
		ShareURL:   req.ShareURL,
		RootName:   resp.RootName,
		ShareID:    resp.ShareID,
		UK:         resp.UK,
		TotalSize:  resp.TotalSize,
		Files:      items,
		SingleFile: resp.SingleFile,
		Extra:      resp.Meta,
		State:      externalSessionState{cookies: cookies},
	}, nil
}

func (e *externalStreamProvider) PrepareSession(ctx context.Context, req NetdiskRequest, cookies, ua string, meta map[string]string) (*ShareEnumResult, error) {
	resp, err := e.execUnary(ctx, pluginRequest{
		Action:  "prepare",
		Request: &req,
		Cookies: cookies,
		UA:      ua,
		Meta:    meta,
	})
	if err != nil {
		return nil, err
	}
	mergedMeta := make(map[string]string, len(meta)+len(resp.Meta))
	for k, v := range meta {
		mergedMeta[k] = v
	}
	for k, v := range resp.Meta {
		mergedMeta[k] = v
	}
	return &ShareEnumResult{
		Provider: e.manifest.ID,
		ShareURL: req.ShareURL,
		RootName: resp.RootName,
		ShareID:  firstNonEmpty(resp.ShareID, mergedMeta["share_id"]),
		UK:       firstNonEmpty(resp.UK, mergedMeta["uk"]),
		Extra:    mergedMeta,
		State:    externalSessionState{cookies: cookies},
	}, nil
}

func (e *externalStreamProvider) StreamEnumerate(ctx context.Context, sess *ShareEnumResult, req NetdiskRequest, ua string, onBatch func([]ShareEnumItem), onProgress func(EnumProgress)) error {
	return e.streamEnumerate(ctx, sess, req, ua, onBatch, onProgress)
}

func (e *externalProviderBase) streamEnumerate(ctx context.Context, sess *ShareEnumResult, req NetdiskRequest, ua string, onBatch func([]ShareEnumItem), onProgress func(EnumProgress)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var cookies string
	var sessHint map[string]string
	if sess != nil {
		cookies = externalSessionCookies(sess)
		sessHint = sess.SessionHint()
	}
	payload, err := json.Marshal(pluginRequest{
		Action:  "enumerate",
		Request: &req,
		Cookies: cookies,
		UA:      ua,
		Session: sessHint,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	cmd := exec.CommandContext(ctx, e.manifest.Command[0], e.manifest.Command[1:]...)
	cmd.Dir = e.baseDir
	cmd.Stdin = bytes.NewReader(payload)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: maxPluginStderrBytes}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动插件 %s 失败：%w", e.manifest.ID, err)
	}

	scanner := bufio.NewScanner(stdoutPipe)
	scanner.Buffer(make([]byte, 64*1024), maxPluginScanLineBytes)

	var streamErr error
	var totalFiles int
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev pluginStreamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			streamErr = fmt.Errorf("插件 %s 流式输出格式无效：%w", e.manifest.ID, err)
			break
		}
		switch ev.Type {
		case "batch":
			raw := ev.Files
			if len(raw) == 0 {
				raw = ev.Items
			}
			batch := convertPluginEnumItems(raw)
			if len(batch) > 0 {
				totalFiles += len(batch)
				if onBatch != nil {
					onBatch(batch)
				}
			}
		case "progress":
			if onProgress != nil {
				onProgress(EnumProgress{
					DirsScanned: ev.DirsScanned,
					FilesFound:  ev.FilesFound,
					TotalBytes:  ev.TotalBytes,
				})
			}
		case "done":
			if sess != nil {
				if ev.RootName != "" && sess.RootName == "" {
					sess.RootName = ev.RootName
				}
				if ev.TotalSize > 0 {
					sess.TotalSize = ev.TotalSize
				}
				if len(ev.Meta) > 0 {
					if sess.Extra == nil {
						sess.Extra = make(map[string]string, len(ev.Meta))
					}
					for k, v := range ev.Meta {
						sess.Extra[k] = v
					}
				}
			}
		case "error":
			if ev.Error != "" {
				streamErr = errors.New(ev.Error)
			} else {
				streamErr = fmt.Errorf("插件 %s 目录枚举失败", e.manifest.ID)
			}
		default:
			// 兼容单行非流式输出：{"ok":true,"files":[...]} 或 {"ok":false,"error":"..."}。
			if ev.OK != nil && !*ev.OK {
				streamErr = errors.New(firstNonEmpty(ev.Error, fmt.Sprintf("插件 %s 目录枚举失败", e.manifest.ID)))
				break
			}
			raw := ev.Files
			if len(raw) == 0 {
				raw = ev.Items
			}
			batch := convertPluginEnumItems(raw)
			if len(batch) > 0 {
				totalFiles += len(batch)
				if onBatch != nil {
					onBatch(batch)
				}
			}
		}
		if streamErr != nil {
			break
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if streamErr != nil {
		return streamErr
	}
	if scanErr != nil {
		return fmt.Errorf("读取插件 %s 输出失败：%w", e.manifest.ID, scanErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("插件 %s 枚举异常退出：%s", e.manifest.ID, msg)
		}
		return fmt.Errorf("插件 %s 枚举异常退出：%w", e.manifest.ID, waitErr)
	}
	if totalFiles == 0 {
		return errors.New("分享里没有可下载的文件（空文件夹）")
	}
	return nil
}

func convertPluginEnumItems(in []pluginEnumItem) []ShareEnumItem {
	if len(in) == 0 {
		return nil
	}
	out := make([]ShareEnumItem, 0, len(in))
	for _, it := range in {
		rel := strings.TrimSpace(it.RelPath)
		if rel == "" {
			rel = it.Name
		}
		name := it.Name
		if name == "" && rel != "" {
			name = filepath.Base(filepath.FromSlash(rel))
		}
		out = append(out, ShareEnumItem{
			FsID:       it.FsID,
			Name:       name,
			RelPath:    rel,
			ServerPath: it.ServerPath,
			Size:       it.Size,
			MD5:        it.MD5,
			Dlink:      it.Dlink,
			ExpiresAt:  it.ExpiresAt,
		})
	}
	return out
}

func convertPluginResolvedFiles(in []pluginResolvedFile) []ResolvedFile {
	if len(in) == 0 {
		return nil
	}
	out := make([]ResolvedFile, 0, len(in))
	for _, rf := range in {
		out = append(out, ResolvedFile{
			Dlink:        rf.Dlink,
			Filename:     rf.Filename,
			Size:         rf.Size,
			TransferPath: rf.TransferPath,
			FsID:         rf.FsID,
			RelPath:      rf.RelPath,
			NeedsCookies: rf.NeedsCookies,
			ExpiresAt:    rf.ExpiresAt,
		})
	}
	return out
}

func parseSpeedLabel(s string) Speed {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "throttled":
		return SpeedThrottled
	case "boosted":
		return SpeedBoosted
	case "full":
		return SpeedFull
	default:
		return SpeedUnknown
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// matchWildcardURL 支持 `*` 通配的线性 URL 匹配（避免正则回溯风险）。
func matchWildcardURL(pattern, target string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	s := strings.ToLower(strings.TrimSpace(target))
	if p == "" {
		return false
	}
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(p) && p[pi] == s[si] {
			pi++
			si++
		} else if pi < len(p) && p[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx >= 0 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// urlMatchesCookieDomains 严格按域名后缀校验主机，防止把 Cookie 泄露到形如 evil<domain> 的钓鱼域。
func urlMatchesCookieDomains(rawURL string, domains []string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, d := range domains {
		d = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(d), "."))
		if d == "" {
			continue
		}
		if host == d || strings.HasSuffix(host, "."+d) {
			return true
		}
	}
	return false
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() >= l.max {
		return len(p), nil
	}
	remain := l.max - l.buf.Len()
	if len(p) > remain {
		_, _ = l.buf.Write(p[:remain])
		return len(p), nil
	}
	return l.buf.Write(p)
}
