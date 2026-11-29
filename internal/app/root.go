package app

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/google/uuid"
	"github.com/meimingqi222/quickget/internal/core"
	"github.com/meimingqi222/quickget/internal/platform"
	view "github.com/meimingqi222/quickget/internal/ui"
)

const (
	BulkAddThreshold    = 3
	CaptureBurstQuietMS = 800
)

type PendingConfirm struct {
	Kind     view.ConfirmKind
	ID       string
	Filename string
	IDs      []string
	Count    int
	URLs     []string
	Jobs     []core.CaptureJob
}

type Root struct {
	ctx                context.Context
	cancel             context.CancelFunc
	post               func(func())
	invalidate         func()
	window             *mygo.Window
	closed             bool
	language           core.Language
	settings           core.Settings
	saveSettings       func(core.Settings)
	persistTasks       func([]core.Task)
	limiter            *core.DownloadLimiter
	activeView         view.View
	status             core.Text
	tasks              []core.Task
	runtime            RuntimeMap
	urlInput           string
	lastClipboard      string
	clipHint           string
	selectedTasks      map[string]bool
	inspectorTask      string
	pendingConfirm     *PendingConfirm
	pendingCaptures    []core.CaptureJob
	captureFlushGen    uint64
	tickRunning        bool
	clipRunning        bool
	inboxRunning       bool
	updateTaskRunning  bool
	updateStatus       core.UpdateStatus
	updateChecking     bool
	showUpdateDialog   bool
	updateLiveMu       sync.Mutex
	updateLiveProgress *core.DownloadProgress

	shell         view.Shell
	confirmDialog view.ConfirmDialog

	readClipboard  func() string
	writeClipboard func(string)
	pickFolder     func() (string, bool)
	raiseWindow    func()
	quitApp        func()
}

func NewRoot(settings core.Settings, tasks []core.Task, post func(func()), invalidate func()) *Root {
	ctx, cancel := context.WithCancel(context.Background())
	cloned := append([]core.Task(nil), tasks...)
	for i := range cloned {
		if cloned[i].Status.IsActive() {
			cloned[i].Status = core.StatusPaused
		}
	}
	r := &Root{
		ctx:           ctx,
		cancel:        cancel,
		post:          post,
		invalidate:    invalidate,
		language:      settings.Language,
		settings:      settings,
		saveSettings:  func(s core.Settings) { s.Save() },
		persistTasks:  core.SaveTasks,
		limiter:       core.NewDownloadLimiter(settings.DownloadLimitBps),
		activeView:    view.ViewAll,
		status:        core.Bilingual(view.TrStatusReady),
		tasks:         cloned,
		selectedTasks: make(map[string]bool),
		updateStatus:  core.UpdateStatus{Kind: core.UpdateIdle, CurrentVersion: core.Version},
		readClipboard: func() string { return mygo.Clipboard.ReadText() },
		writeClipboard: func(s string) {
			mygo.Clipboard.WriteText(s)
		},
		pickFolder: func() (string, bool) {
			paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
				Title:     view.TrBtnBrowse(settings.Language),
				Directory: true,
			})
			if err != nil || len(paths) == 0 {
				return "", false
			}
			return paths[0], true
		},
		quitApp: func() { mygo.App.Quit() },
	}
	r.raiseWindow = func() {
		if r.window != nil && !r.window.IsDestroyed() {
			r.window.Show()
			r.window.Focus()
		}
	}
	return r
}

func (r *Root) publish(fn func()) {
	if r.post == nil {
		if !r.closed {
			fn()
			r.changed()
		}
		return
	}
	r.post(func() {
		if !r.closed {
			fn()
			r.changed()
		}
	})
}

func (r *Root) changed() {
	if r.invalidate != nil {
		r.invalidate()
	}
}

func (r *Root) Close() {
	if r.closed {
		return
	}
	r.closed = true
	r.cancel()
	r.runtime.StopAll()
}

func (r *Root) Persist() {
	if r.persistTasks != nil {
		r.persistTasks(r.tasks)
	}
}

func (r *Root) ToggleLanguage() {
	r.language = r.language.Toggle()
	r.settings.Language = r.language
	if r.saveSettings != nil {
		r.saveSettings(r.settings)
	}
	r.changed()
}

func (r *Root) CountActive() int {
	var n int
	for _, t := range r.tasks {
		if t.Status.IsOpen() {
			n++
		}
	}
	return n
}

func (r *Root) CountDone() int {
	var n int
	for _, t := range r.tasks {
		if t.Status == core.StatusCompleted {
			n++
		}
	}
	return n
}

func (r *Root) CountFailed() int {
	var n int
	for _, t := range r.tasks {
		if t.Status == core.StatusFailed || t.Status == core.StatusCancelled {
			n++
		}
	}
	return n
}

func (r *Root) CountPausable() int {
	var n int
	for _, t := range r.tasks {
		if t.Status == core.StatusQueued || t.Status == core.StatusProbing || t.Status == core.StatusDownloading {
			n++
		}
	}
	return n
}

func (r *Root) CountPaused() int {
	var n int
	for _, t := range r.tasks {
		if t.Status == core.StatusPaused {
			n++
			continue
		}
		if t.Status == core.StatusProbing || t.Status == core.StatusDownloading {
			if slot := r.runtime.Get(t.ID); slot != nil && slot.Ctrl.IsPause() {
				n++
			}
		}
	}
	return n
}

func (r *Root) SubmitURL() {
	if r.pendingConfirm != nil {
		return
	}
	raw := r.urlInput
	r.AddURLs(raw)
	if r.pendingConfirm != nil && r.pendingConfirm.Kind == view.ConfirmAddURLs {
		return
	}
	if r.urlInput != "" && len(core.ExtractURLs(raw)) > 0 {
		r.urlInput = ""
		r.changed()
	}
}

func (r *Root) PasteClipboard() {
	if r.readClipboard == nil {
		return
	}
	if text := r.readClipboard(); text != "" {
		r.urlInput = text
		r.clipHint = ""
		r.changed()
	}
}

func (r *Root) AddURLs(raw string) {
	if r.pendingConfirm != nil {
		return
	}
	urls := CollectDownloadableURLs(raw)
	if len(urls) == 0 {
		r.status = core.Bilingual(view.TrStatusBadURL)
		r.changed()
		return
	}
	if ShouldConfirmBulk(len(urls)) {
		r.pendingConfirm = &PendingConfirm{
			Kind:  view.ConfirmAddURLs,
			Count: len(urls),
			URLs:  urls,
		}
		r.changed()
		return
	}
	r.commitURLs(urls)
}

func (r *Root) commitURLs(urls []string) {
	var lastName string
	var hasKind bool
	var lastKind core.AdoptKind
	for _, u := range urls {
		proto := core.DetectProtocol(u)
		if proto == core.ProtocolUnknown {
			continue
		}
		if adopted, ok := core.AdoptExistingTask(r.tasks, u, "", "", ""); ok {
			lastName = adopted.Name
			hasKind = true
			lastKind = adopted.Kind
			continue
		}
		var filenameRaw string
		switch proto {
		case core.ProtocolHLS:
			filenameRaw = core.DefaultHLSFilename(u)
		case core.ProtocolMagnet:
			filenameRaw = core.FilenameFromSource(u)
		default:
			filenameRaw = core.FilenameFromURL(u)
		}
		filename, dest := core.UniquePath(r.settings.SaveDir, filenameRaw)
		outputDir := ""
		if proto == core.ProtocolMagnet {
			outputDir = dest
		}
		task := core.Task{
			ID:          uuid.NewString(),
			URL:         u,
			Filename:    filename,
			SaveDir:     r.settings.SaveDir,
			Protocol:    proto,
			Status:      core.StatusQueued,
			Connections: r.settings.ConnectionsClamped(),
			CreatedAt:   time.Now().Unix(),
			OutputDir:   outputDir,
		}
		lastName = filename
		hasKind = false
		r.tasks = slices.Insert(r.tasks, 0, task)
	}
	if lastName != "" {
		switch {
		case hasKind && lastKind == core.AdoptCompleted:
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAlreadyDone(l, lastName) })
		case hasKind && lastKind == core.AdoptActive:
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAlready(l, lastName) })
		default:
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAdded(l, lastName) })
		}
	}
	r.Persist()
	r.PumpQueue()
	r.changed()
}

func (r *Root) AddCapture(job core.CaptureJob) {
	r.ingestCapture(job, core.StatusQueued)
}

func (r *Root) ingestCapture(job core.CaptureJob, status core.TaskStatus) {
	if job.Netdisk != nil {
		r.ingestNetdisk(*job.Netdisk, job.UA, job.Cookies)
		return
	}
	u := strings.TrimSpace(job.URL)
	if u == "" {
		return
	}
	proto := core.DetectProtocol(u)
	if proto == core.ProtocolUnknown {
		r.status = core.Bilingual(view.TrStatusBadURL)
		r.changed()
		return
	}
	if adopted, ok := core.AdoptExistingTask(r.tasks, u, job.Cookies, job.Referer, job.UA); ok {
		name := adopted.Name
		switch adopted.Kind {
		case core.AdoptRequeued:
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAdded(l, name) })
		case core.AdoptActive:
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAlready(l, name) })
		case core.AdoptCompleted:
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAlreadyDone(l, name) })
		}
		r.Persist()
		r.PumpQueue()
		if r.raiseWindow != nil {
			r.raiseWindow()
		}
		r.changed()
		return
	}
	filenameRaw := strings.TrimSpace(job.Filename)
	if filenameRaw == "" {
		switch proto {
		case core.ProtocolHLS:
			filenameRaw = core.DefaultHLSFilename(u)
		case core.ProtocolMagnet:
			filenameRaw = core.FilenameFromSource(u)
		default:
			filenameRaw = core.FilenameFromURL(u)
		}
	}
	filename, dest := core.UniquePath(r.settings.SaveDir, filenameRaw)
	outputDir := ""
	if proto == core.ProtocolMagnet {
		outputDir = dest
	}
	task := core.Task{
		ID:             uuid.NewString(),
		URL:            u,
		Filename:       filename,
		SaveDir:        r.settings.SaveDir,
		Protocol:       proto,
		Status:         status,
		Connections:    r.settings.ConnectionsClamped(),
		CreatedAt:      time.Now().Unix(),
		Referer:        job.Referer,
		Cookies:        job.Cookies,
		UserAgent:      job.UA,
		OutputDir:      outputDir,
		MaxPartSize:    job.MaxPartSize,
		CleanupPaths:   job.CleanupPaths,
		CleanupCookies: job.CleanupCookies,
	}
	r.tasks = slices.Insert(r.tasks, 0, task)
	if status == core.StatusPaused {
		r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusPaused(l, filename) })
	} else {
		r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusAdded(l, filename) })
	}
	r.Persist()
	r.PumpQueue()
	if r.raiseWindow != nil {
		r.raiseWindow()
	}
	r.changed()
}

func (r *Root) ingestNetdisk(nd core.NetdiskRequest, ua, cookies string) {
	provider, ok := core.FindProvider(nd.Provider, nd.ShareURL)
	if !ok {
		share := strings.TrimSpace(nd.ShareURL)
		r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskUnsupported(l, share) })
		r.changed()
		return
	}
	r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskResolving(l, provider.DisplayName()) })
	r.changed()
	if ua == "" {
		ua = r.settings.UserAgent
	}
	apiUA := ua
	shareReferer := nd.ShareURL
	netdiskCookies := cookies
	go func() {
		account, _ := provider.CheckLogin(strings.TrimSpace(cookies), apiUA)
		// 支持流式探测的网盘插件：先做 <1s 轻量顶层探测。
		// - 顶层明确仅 1 个普通文件 -> 换链后建单条 HTTP 任务；
		// - 顶层含文件夹或 >=2 个文件 -> 立刻建 1 条 ProtocolNetdisk 聚合任务，
		//   由 DownloadNetdiskBatch 内部并发扫描 + 并发下载实现「边扫边下」秒级起跑！
		if sp, ok := provider.(core.ShareStreamProvider); ok {
			probed, err := sp.ProbeRoot(r.ctx, nd, strings.TrimSpace(cookies), apiUA)
			if err != nil {
				r.publish(func() {
					r.applyNetdiskResult(provider, shareReferer, account, nil, err, ua, netdiskCookies)
				})
				return
			}
			if probed.IsSingleFile() {
				files, rerr := sp.ResolveBatch(r.ctx, probed, probed.Files, apiUA)
				r.publish(func() {
					r.applyNetdiskResult(provider, shareReferer, account, files, rerr, ua, netdiskCookies)
				})
				return
			}
			r.publish(func() {
				r.applyNetdiskBatchStreaming(provider, nd, probed, account, ua, netdiskCookies)
			})
			return
		}
		files, err := provider.Resolve(nd, strings.TrimSpace(cookies), apiUA)
		r.publish(func() {
			r.applyNetdiskResult(provider, shareReferer, account, files, err, ua, netdiskCookies)
		})
	}()
}

// applyNetdiskBatchStreaming 立刻创建 1 条 ProtocolNetdisk 聚合任务并启动，
// 不等待完整目录扫描结束，实现「边扫边下」秒级起跑。
func (r *Root) applyNetdiskBatchStreaming(
	provider core.ShareProvider,
	nd core.NetdiskRequest,
	probed *core.ShareEnumResult,
	account core.AccountInfo,
	ua, netdiskCookies string,
) {
	name := provider.DisplayName()
	if probed == nil {
		r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskFail(l, name, "分享里没有可下载的文件") })
		return
	}

	// 若同分享链接已有聚合任务，更新凭证并重新排队，不重复建任务。
	for i := range r.tasks {
		t := &r.tasks[i]
		if t.Protocol == core.ProtocolNetdisk && t.Netdisk != nil && t.Netdisk.ShareURL == nd.ShareURL && t.Netdisk.Dir == nd.Dir {
			t.Cookies = netdiskCookies
			if ua != "" {
				t.UserAgent = ua
			}
			if nd.JSToken != "" {
				t.Netdisk.JSToken = nd.JSToken
			}
			if nd.Sekey != nil && strings.TrimSpace(*nd.Sekey) != "" {
				t.Netdisk.Sekey = strings.TrimSpace(*nd.Sekey)
			}
			if t.Status == core.StatusPaused || t.Status == core.StatusFailed || t.Status == core.StatusCancelled {
				t.Status = core.StatusQueued
				t.Error = ""
				t.StartedAt = nil
				t.FinishedAt = nil
			}
			r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskAlready(l, name, max(t.Netdisk.TotalFiles, 1)) })
			r.Persist()
			r.PumpQueue()
			if r.raiseWindow != nil {
				r.raiseWindow()
			}
			return
		}
	}

	taskID := uuid.NewString()
	folderName, outDir := core.UniquePath(r.settings.SaveDir, probed.RootName)
	manifestPath, _ := core.NetdiskManifestPath(taskID)
	var sekey string
	if nd.Sekey != nil {
		sekey = strings.TrimSpace(*nd.Sekey)
	}
	task := core.Task{
		ID:          taskID,
		URL:         nd.ShareURL,
		Filename:    folderName,
		SaveDir:     r.settings.SaveDir,
		Protocol:    core.ProtocolNetdisk,
		Status:      core.StatusQueued,
		Connections: r.settings.ConnectionsClamped(),
		CreatedAt:   time.Now().Unix(),
		Referer:     nd.ShareURL,
		Cookies:     netdiskCookies,
		UserAgent:   ua,
		OutputDir:   outDir,
		MaxPartSize: provider.MaxPartSize(),
		Netdisk: &core.NetdiskTaskMeta{
			Provider:     provider.ID(),
			ShareURL:     nd.ShareURL,
			Dir:          nd.Dir,
			Sekey:        sekey,
			JSToken:      nd.JSToken,
			ManifestPath: manifestPath,
			Scanning:     true,
		},
	}
	r.tasks = slices.Insert(r.tasks, 0, task)
	r.status = core.Bilingual(func(l core.Language) string {
		if l == core.LanguageEn {
			return fmt.Sprintf("%s: started folder \"%s\" (scanning while downloading…)", name, folderName)
		}
		return fmt.Sprintf("%s：已开始下载文件夹「%s」（边扫边下中…）", name, folderName)
	})
	_ = account
	r.Persist()
	r.PumpQueue()
	if r.raiseWindow != nil {
		r.raiseWindow()
	}
}

func (r *Root) applyNetdiskResult(
	provider core.ShareProvider,
	referer string,
	account core.AccountInfo,
	files []core.ResolvedFile,
	err error,
	ua, netdiskCookies string,
) {
	name := provider.DisplayName()
	if err != nil {
		msg := err.Error()
		r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskFail(l, name, msg) })
		return
	}
	if len(files) == 0 {
		r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskFail(l, name, "分享里没有可下载的文件") })
		return
	}
	count := len(files)
	var added, known int
	for _, f := range files {
		dlOpts := core.ResolveDownloadOptions(provider, f, netdiskCookies, referer, ua)
		if unused, ok := r.adoptNetdiskFile(referer, f, dlOpts, netdiskCookies); ok {
			known++
			if len(unused) > 0 {
				r.scheduleOrphanTransferCleanup(provider.ID(), referer, unused, netdiskCookies)
			}
			continue
		}
		var cleanup []string
		var cleanupCookies string
		if f.TransferPath != "" {
			cleanup = []string{f.TransferPath}
			cleanupCookies = netdiskCookies
		}
		r.AddCapture(core.CaptureJob{
			URL:            f.Dlink,
			Cookies:        dlOpts.Cookies,
			Referer:        dlOpts.Referer,
			UA:             dlOpts.UA,
			Filename:       f.Filename,
			MaxPartSize:    dlOpts.MaxPartSize,
			CleanupPaths:   cleanup,
			CleanupCookies: cleanupCookies,
		})
		added++
	}
	if added == 0 {
		r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskAlready(l, name, known) })
	} else {
		r.status = core.Bilingual(func(l core.Language) string { return view.TrNetdiskAdded(l, name, count, account) })
	}
	if known > 0 {
		r.Persist()
		r.PumpQueue()
	}
}

func (r *Root) adoptNetdiskFile(referer string, file core.ResolvedFile, dlOpts core.HTTPDownloadOptions, cleanupCookies string) ([]string, bool) {
	idx := -1
	for i := range r.tasks {
		if r.tasks[i].Referer == referer && r.tasks[i].Filename == file.Filename {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, false
	}
	task := &r.tasks[idx]
	requeue := func() {
		task.URL = file.Dlink
		task.UserAgent = dlOpts.UA
		task.Cookies = dlOpts.Cookies
		task.MaxPartSize = dlOpts.MaxPartSize
		if file.TransferPath != "" {
			task.CleanupPaths = []string{file.TransferPath}
			task.CleanupCookies = cleanupCookies
		} else {
			task.CleanupPaths = nil
			task.CleanupCookies = ""
		}
		task.Status = core.StatusQueued
		task.Error = ""
		task.StartedAt = nil
		task.FinishedAt = nil
	}
	switch task.Status {
	case core.StatusCompleted:
		if _, err := os.Stat(task.DestPath()); err != nil {
			requeue()
			return nil, true
		}
		if file.TransferPath != "" {
			return []string{file.TransferPath}, true
		}
		return nil, true
	case core.StatusPaused, core.StatusFailed, core.StatusCancelled:
		requeue()
		return nil, true
	case core.StatusQueued, core.StatusProbing, core.StatusDownloading:
		if file.TransferPath != "" {
			if !slices.Contains(task.CleanupPaths, file.TransferPath) {
				task.CleanupPaths = append(task.CleanupPaths, file.TransferPath)
			}
			task.CleanupCookies = cleanupCookies
		}
		return nil, true
	}
	return nil, true
}

func (r *Root) scheduleTransferCleanup(id string, paths []string, cookies string) {
	pathsCopy := append([]string(nil), paths...)
	var providerID, shareURL string
	for i := range r.tasks {
		if r.tasks[i].ID == id {
			shareURL = r.tasks[i].Referer
			if r.tasks[i].Netdisk != nil {
				providerID = r.tasks[i].Netdisk.Provider
				if r.tasks[i].Netdisk.ShareURL != "" {
					shareURL = r.tasks[i].Netdisk.ShareURL
				}
			}
			break
		}
	}
	go func() {
		err := core.CleanupProviderTransfers(r.ctx, providerID, shareURL, cookies, pathsCopy)
		r.publish(func() {
			if err != nil {
				core.Logf("网盘转存临时文件尚未清理，将在下次启动重试：%v", err)
				return
			}
			for i := range r.tasks {
				if r.tasks[i].ID == id && slices.Equal(r.tasks[i].CleanupPaths, pathsCopy) {
					r.tasks[i].CleanupPaths = nil
					r.tasks[i].CleanupCookies = ""
					r.Persist()
					break
				}
			}
		})
	}()
}

func (r *Root) RetryPendingTransferCleanups() {
	for _, t := range r.tasks {
		if t.Status == core.StatusCompleted && len(t.CleanupPaths) > 0 && t.CleanupCookies != "" {
			r.scheduleTransferCleanup(t.ID, t.CleanupPaths, t.CleanupCookies)
		}
	}
}

func (r *Root) scheduleOrphanTransferCleanup(providerID, shareURL string, paths []string, cookies string) {
	pathsCopy := append([]string(nil), paths...)
	go func() {
		if err := core.CleanupProviderTransfers(r.ctx, providerID, shareURL, cookies, pathsCopy); err != nil {
			core.Logf("网盘未使用的转存副本清理失败：%v", err)
		}
	}()
}

func (r *Root) transferCleanupRequestPaths(id string, paths []string) []string {
	var dirs []string
	for _, p := range paths {
		if d, ok := TransferDir(p); ok {
			dirs = append(dirs, d)
		}
	}
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	if len(dirs) == 0 {
		return append([]string(nil), paths...)
	}
	for _, t := range r.tasks {
		if t.ID == id || !t.Status.IsOpen() {
			continue
		}
		for _, other := range t.CleanupPaths {
			if d, ok := TransferDir(other); ok && slices.Contains(dirs, d) {
				return append([]string(nil), paths...)
			}
		}
	}
	return dirs
}

func (r *Root) BufferCaptures(jobs []core.CaptureJob) {
	if len(jobs) == 0 {
		return
	}
	if r.pendingConfirm != nil && r.pendingConfirm.Kind == view.ConfirmAddCaptures {
		r.pendingConfirm.Jobs = append(r.pendingConfirm.Jobs, jobs...)
		r.pendingConfirm.Count = len(r.pendingConfirm.Jobs)
		if r.raiseWindow != nil {
			r.raiseWindow()
		}
		r.changed()
		return
	}
	r.pendingCaptures = append(r.pendingCaptures, jobs...)
	if len(r.pendingCaptures) >= BulkAddThreshold && r.pendingConfirm == nil {
		pending := r.pendingCaptures
		r.pendingCaptures = nil
		r.pendingConfirm = &PendingConfirm{
			Kind:  view.ConfirmAddCaptures,
			Count: len(pending),
			Jobs:  pending,
		}
		if r.raiseWindow != nil {
			r.raiseWindow()
		}
		r.changed()
		return
	}
	r.scheduleCaptureFlush()
}

func (r *Root) scheduleCaptureFlush() {
	r.captureFlushGen++
	gen := r.captureFlushGen
	go func() {
		time.Sleep(CaptureBurstQuietMS * time.Millisecond)
		r.publish(func() {
			if r.captureFlushGen == gen {
				r.flushCaptures()
			}
		})
	}()
}

func (r *Root) flushCaptures() {
	if r.pendingConfirm != nil || len(r.pendingCaptures) == 0 {
		return
	}
	jobs := r.pendingCaptures
	r.pendingCaptures = nil
	if ShouldConfirmBulk(len(jobs)) {
		r.pendingConfirm = &PendingConfirm{
			Kind:  view.ConfirmAddCaptures,
			Count: len(jobs),
			Jobs:  jobs,
		}
		if r.raiseWindow != nil {
			r.raiseWindow()
		}
		r.changed()
		return
	}
	for _, job := range jobs {
		r.AddCapture(job)
	}
}

func (r *Root) StartInboxWatch() {
	if r.inboxRunning {
		return
	}
	r.inboxRunning = true
	go func() {
		ticker := time.NewTicker(400 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				r.publish(func() {
					raise := core.TakeRaise()
					jobs := core.DrainCaptures()
					if raise && len(jobs) == 0 && r.pendingConfirm == nil && r.raiseWindow != nil {
						r.raiseWindow()
					}
					if len(jobs) > 0 {
						r.BufferCaptures(jobs)
					}
				})
			}
		}
	}()
}

func (r *Root) PumpQueue() {
	cap := int(r.settings.MaxConcurrentClamped())
	for r.runtime.ActiveCount() < cap {
		var nextID string
		for _, t := range r.tasks {
			if t.Status == core.StatusQueued {
				nextID = t.ID
				break
			}
		}
		if nextID == "" {
			break
		}
		r.startTask(nextID)
	}
	r.StartTick()
}

func (r *Root) startTask(id string) {
	idx := -1
	for i := range r.tasks {
		if r.tasks[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 || r.runtime.Get(id) != nil {
		return
	}
	r.tasks[idx].Status = core.StatusDownloading
	r.tasks[idx].Error = ""
	if r.tasks[idx].StartedAt == nil {
		now := time.Now().Unix()
		r.tasks[idx].StartedAt = &now
	}
	task := r.tasks[idx]
	ua := task.UserAgent
	if ua == "" {
		ua = r.settings.UserAgent
	}
	ctrl := core.NewControl()
	progress := core.NewLiveProgress(task.Downloaded, task.Size)
	meta := core.NewLiveMeta()
	if len(task.Files) > 0 {
		meta.SetFiles(task.Files)
	}
	limiter := r.limiter
	proxy := r.settings.Proxy()
	r.runtime.Insert(id, &RuntimeSlot{Ctrl: ctrl, Progress: progress, Meta: meta})
	r.Persist()

	go func() {
		outcome := core.RunTask(&task, ua, progress, ctrl, meta, limiter, proxy)
		r.publish(func() {
			r.applyOutcome(id, outcome)
			r.runtime.Remove(id)
			r.Persist()
			r.PumpQueue()
		})
	}()
}

func (r *Root) applyOutcome(id string, outcome core.JobOutcome) {
	var snap core.LiveMetaSnapshot
	pauseStillWanted := true
	if slot := r.runtime.Get(id); slot != nil {
		snap = slot.Meta.Snapshot()
		pauseStillWanted = slot.Ctrl.IsPause()
	}
	idx := -1
	for i := range r.tasks {
		if r.tasks[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	t := &r.tasks[idx]
	if snap.Filename != "" {
		t.Filename = snap.Filename
	}
	if len(snap.Files) > 0 {
		t.Files = snap.Files
	}
	if snap.OutputDir != "" {
		t.OutputDir = snap.OutputDir
	}
	if t.Netdisk != nil && (snap.TotalFiles > 0 || t.Netdisk.Scanning) {
		t.Netdisk.TotalFiles = snap.TotalFiles
		t.Netdisk.CompletedFiles = snap.CompletedFiles
		t.Netdisk.FailedFiles = snap.FailedFiles
		t.Netdisk.Scanning = false
	}
	t.Peers = snap.Peers

	var cleanupPaths []string
	var cleanupCookies string
	switch outcome.Kind {
	case core.OutcomeCompleted:
		t.Status = core.StatusCompleted
		t.Size = outcome.Size
		t.Downloaded = outcome.Size
		now := time.Now().Unix()
		t.FinishedAt = &now
		t.Error = ""
		if (t.Protocol == core.ProtocolMagnet || t.Protocol == core.ProtocolNetdisk) && outcome.Path != "" {
			t.OutputDir = outcome.Path
		}
		if outcome.Path != "" {
			base := strings.TrimRight(outcome.Path, `/\`)
			if i := strings.LastIndexAny(base, `/\`); i >= 0 {
				base = base[i+1:]
			}
			if base != "" && (!core.IsBtPlaceholder(base) || core.IsBtPlaceholder(t.Filename)) {
				t.Filename = base
			}
		}
		for i := range t.Files {
			t.Files[i].Downloaded = t.Files[i].Size
		}
		t.Peers = core.BtPeers{}
		name := t.Filename
		r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusDone(l, name) })
		if len(t.CleanupPaths) > 0 && t.CleanupCookies != "" {
			cleanupPaths = append([]string(nil), t.CleanupPaths...)
			cleanupCookies = t.CleanupCookies
		}
	case core.OutcomePaused:
		t.Downloaded = outcome.Downloaded
		if outcome.Size > 0 {
			t.Size = outcome.Size
		}
		t.Status = StatusAfterEnginePause(pauseStillWanted)
		if pauseStillWanted {
			name := t.Filename
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusPaused(l, name) })
		} else {
			t.Error = ""
		}
	case core.OutcomeCancelled:
		t.Status = core.StatusCancelled
		now := time.Now().Unix()
		t.FinishedAt = &now
		t.Peers = core.BtPeers{}
	case core.OutcomeFailed:
		t.Status = core.StatusFailed
		t.Error = outcome.Error
		now := time.Now().Unix()
		t.FinishedAt = &now
		msg := outcome.Error
		r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusFail(l, msg) })
	}

	if len(cleanupPaths) > 0 {
		reqPaths := r.transferCleanupRequestPaths(id, cleanupPaths)
		if !slices.Equal(reqPaths, cleanupPaths) {
			r.tasks[idx].CleanupPaths = append([]string(nil), reqPaths...)
		}
		r.scheduleTransferCleanup(id, reqPaths, cleanupCookies)
	}
}

func (r *Root) PauseTask(id string) {
	for i := range r.tasks {
		if r.tasks[i].ID == id && r.tasks[i].Status == core.StatusQueued {
			r.tasks[i].Status = core.StatusPaused
			r.Persist()
			r.changed()
			return
		}
	}
	r.runtime.Pause(id)
	r.changed()
}

func (r *Root) PauseAll() {
	var queued, active int
	for i := range r.tasks {
		switch r.tasks[i].Status {
		case core.StatusQueued:
			r.tasks[i].Status = core.StatusPaused
			queued++
		case core.StatusProbing, core.StatusDownloading:
			active++
		}
	}
	r.runtime.PauseAll()
	n := queued + active
	if n == 0 {
		return
	}
	if queued > 0 {
		r.Persist()
	}
	r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusPausedAll(l, n) })
	r.changed()
}

func (r *Root) ResumeTask(id string) {
	for i := range r.tasks {
		if r.tasks[i].ID == id {
			r.tasks[i].Status = core.StatusQueued
			r.tasks[i].Error = ""
			break
		}
	}
	r.Persist()
	r.PumpQueue()
	r.changed()
}

func (r *Root) ResumeAll() {
	var n int
	for i := range r.tasks {
		t := &r.tasks[i]
		if (t.Status == core.StatusProbing || t.Status == core.StatusDownloading) && r.runtime.Get(t.ID) != nil && r.runtime.Get(t.ID).Ctrl.IsPause() {
			n++
		} else if t.Status == core.StatusPaused {
			t.Status = core.StatusQueued
			t.Error = ""
			n++
		}
	}
	r.runtime.ResumeAll()
	if n == 0 {
		return
	}
	r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusResumedAll(l, n) })
	r.Persist()
	r.PumpQueue()
	r.changed()
}

func (r *Root) RequestRemoveTask(id string) {
	for _, t := range r.tasks {
		if t.ID == id {
			r.pendingConfirm = &PendingConfirm{
				Kind:     view.ConfirmRemoveTask,
				ID:       t.ID,
				Filename: t.Filename,
			}
			r.changed()
			return
		}
	}
}

func (r *Root) RequestClearDone() {
	count := r.CountDone()
	if count == 0 {
		return
	}
	r.pendingConfirm = &PendingConfirm{
		Kind:  view.ConfirmClearDone,
		Count: count,
	}
	r.changed()
}

func (r *Root) RequestRemoveSelected() {
	if len(r.selectedTasks) == 0 {
		return
	}
	var ids []string
	for _, t := range r.tasks {
		if r.selectedTasks[t.ID] {
			ids = append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	r.pendingConfirm = &PendingConfirm{
		Kind:  view.ConfirmRemoveSelectedTasks,
		IDs:   ids,
		Count: len(ids),
	}
	r.changed()
}

func (r *Root) DismissConfirm() {
	pc := r.pendingConfirm
	r.pendingConfirm = nil
	if pc == nil {
		return
	}
	if pc.Kind == view.ConfirmAddCaptures {
		n := len(pc.Jobs)
		for _, job := range pc.Jobs {
			r.ingestCapture(job, core.StatusPaused)
		}
		if n > 0 {
			r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusHeldCaptures(l, n) })
		}
	}
	if len(r.pendingCaptures) > 0 {
		r.scheduleCaptureFlush()
	}
	r.changed()
}

func (r *Root) ConfirmPending() {
	pc := r.pendingConfirm
	r.pendingConfirm = nil
	if pc == nil {
		return
	}
	switch pc.Kind {
	case view.ConfirmRemoveTask:
		r.RemoveTask(pc.ID)
	case view.ConfirmRemoveSelectedTasks:
		r.RemoveMultipleTasks(pc.IDs)
	case view.ConfirmClearDone:
		r.ClearDone()
	case view.ConfirmAddURLs:
		r.commitURLs(pc.URLs)
		r.urlInput = ""
	case view.ConfirmAddCaptures:
		for _, job := range pc.Jobs {
			r.AddCapture(job)
		}
	}
	if len(r.pendingCaptures) > 0 {
		r.scheduleCaptureFlush()
	}
	r.changed()
}

func (r *Root) RemoveTask(id string) {
	r.runtime.Stop(id)
	var removed *core.Task
	for i := range r.tasks {
		if r.tasks[i].ID == id {
			t := r.tasks[i]
			removed = &t
			r.tasks = slices.Delete(r.tasks, i, i+1)
			break
		}
	}
	slot := r.runtime.Get(id)
	var liveMeta *core.LiveMeta
	if slot != nil {
		liveMeta = slot.Meta
	}
	waitForStop := slot != nil
	delete(r.selectedTasks, id)
	if r.inspectorTask == id {
		r.inspectorTask = ""
	}
	r.status = core.Bilingual(view.TrStatusTrashed)
	r.Persist()
	r.changed()

	if !waitForStop {
		if removed != nil {
			if removed.Netdisk != nil && removed.Netdisk.ManifestPath != "" {
				core.RemoveNetdiskManifest(removed.Netdisk.ManifestPath)
			}
			if len(removed.CleanupPaths) > 0 && removed.CleanupCookies != "" {
				var pid string
				if removed.Netdisk != nil {
					pid = removed.Netdisk.Provider
				}
				r.scheduleOrphanTransferCleanup(pid, removed.Referer, removed.CleanupPaths, removed.CleanupCookies)
			}
			paths := LeftoverPathsForRemove(*removed, liveMeta)
			go core.TrashPaths(paths)
		}
		r.runtime.Remove(id)
		return
	}

	go func() {
		for range 50 {
			time.Sleep(100 * time.Millisecond)
			var gone bool
			done := make(chan struct{})
			r.publish(func() {
				gone = r.runtime.Get(id) == nil
				close(done)
			})
			select {
			case <-done:
			case <-r.ctx.Done():
				return
			}
			if gone {
				break
			}
		}
		if removed != nil {
			if removed.Netdisk != nil && removed.Netdisk.ManifestPath != "" {
				core.RemoveNetdiskManifest(removed.Netdisk.ManifestPath)
			}
			core.TrashPaths(LeftoverPathsForRemove(*removed, liveMeta))
			if len(removed.CleanupPaths) > 0 && removed.CleanupCookies != "" {
				var pid string
				if removed.Netdisk != nil {
					pid = removed.Netdisk.Provider
				}
				if err := core.CleanupProviderTransfers(r.ctx, pid, removed.Referer, removed.CleanupCookies, removed.CleanupPaths); err != nil {
					core.Logf("删除任务后的网盘转存清理失败：%v", err)
				}
			}
		}
		r.publish(func() {
			r.runtime.Remove(id)
		})
	}()
}

func (r *Root) RemoveMultipleTasks(ids []string) {
	count := len(ids)
	for _, id := range ids {
		r.RemoveTask(id)
	}
	clear(r.selectedTasks)
	r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusRemovedN(l, count) })
	r.changed()
}

func (r *Root) ClearDone() {
	var remaining []core.Task
	for _, t := range r.tasks {
		if t.Status == core.StatusCompleted {
			if t.Netdisk != nil && t.Netdisk.ManifestPath != "" {
				core.RemoveNetdiskManifest(t.Netdisk.ManifestPath)
			}
			if len(t.CleanupPaths) > 0 && t.CleanupCookies != "" {
				var pid string
				if t.Netdisk != nil {
					pid = t.Netdisk.Provider
				}
				r.scheduleOrphanTransferCleanup(pid, t.Referer, t.CleanupPaths, t.CleanupCookies)
			}
			delete(r.selectedTasks, t.ID)
			if r.inspectorTask == t.ID {
				r.inspectorTask = ""
			}
			continue
		}
		remaining = append(remaining, t)
	}
	r.tasks = remaining
	r.Persist()
	r.changed()
}

func (r *Root) ToggleSelectTask(id string) {
	if r.selectedTasks[id] {
		delete(r.selectedTasks, id)
	} else {
		r.selectedTasks[id] = true
	}
	r.changed()
}

func (r *Root) SelectAllVisible(ids []string) {
	for _, id := range ids {
		r.selectedTasks[id] = true
	}
	r.changed()
}

func (r *Root) ClearSelection() {
	clear(r.selectedTasks)
	r.changed()
}

func (r *Root) ToggleSelectAllVisible(ids []string) {
	if len(ids) == 0 {
		return
	}
	all := true
	for _, id := range ids {
		if !r.selectedTasks[id] {
			all = false
			break
		}
	}
	if all {
		for _, id := range ids {
			delete(r.selectedTasks, id)
		}
	} else {
		for _, id := range ids {
			r.selectedTasks[id] = true
		}
	}
	r.changed()
}

func (r *Root) PauseSelected() {
	var n int
	for i := range r.tasks {
		t := &r.tasks[i]
		if !r.selectedTasks[t.ID] {
			continue
		}
		if t.Status == core.StatusQueued {
			t.Status = core.StatusPaused
			n++
		} else if t.Status.IsActive() {
			r.runtime.Pause(t.ID)
			n++
		}
	}
	if n > 0 {
		r.Persist()
		r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusPausedN(l, n) })
	}
	r.changed()
}

func (r *Root) ResumeSelected() {
	var n int
	for i := range r.tasks {
		t := &r.tasks[i]
		if !r.selectedTasks[t.ID] {
			continue
		}
		if t.Status == core.StatusPaused || t.Status == core.StatusFailed || t.Status == core.StatusCancelled {
			t.Status = core.StatusQueued
			t.Error = ""
			n++
		}
	}
	if n > 0 {
		r.Persist()
		r.PumpQueue()
		r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusResumedN(l, n) })
	}
	r.changed()
}

func (r *Root) CopySelectedURLs() {
	var urls []string
	for _, t := range r.tasks {
		if r.selectedTasks[t.ID] {
			urls = append(urls, t.URL)
		}
	}
	if len(urls) == 0 {
		return
	}
	count := len(urls)
	if r.writeClipboard != nil {
		r.writeClipboard(strings.Join(urls, "\n"))
	}
	r.status = core.Bilingual(func(l core.Language) string {
		if l == core.LanguageEn {
			return fmt.Sprintf("Copied %d URLs to clipboard", count)
		}
		return fmt.Sprintf("已复制 %d 条链接到剪贴板", count)
	})
	r.changed()
}

func (r *Root) CopyText(text, notice string) {
	if r.writeClipboard != nil {
		r.writeClipboard(text)
	}
	r.status = core.SameText(notice)
	r.changed()
}

func (r *Root) ToggleInspector(id string) {
	if r.inspectorTask == id {
		r.inspectorTask = ""
	} else {
		r.inspectorTask = id
		r.shell.InspectorScroll = ui.ScrollState{}
	}
	r.changed()
}

func (r *Root) CloseInspector() {
	r.inspectorTask = ""
	r.changed()
}

func (r *Root) OpenTask(id string) {
	for _, t := range r.tasks {
		if t.ID == id {
			platform.OpenInDefaultApp(t.DestPath())
			return
		}
	}
}

func (r *Root) RevealTask(id string) {
	for _, t := range r.tasks {
		if t.ID == id {
			platform.RevealInExplorer(t.DestPath())
			return
		}
	}
}

func (r *Root) RevealTaskFile(id, filePath string) {
	for _, t := range r.tasks {
		if t.ID == id {
			for _, f := range t.Files {
				if f.Path == filePath {
					p := t.FileDiskPath(f)
					if _, err := os.Stat(p); err == nil {
						platform.RevealInExplorer(p)
						return
					}
				}
			}
			platform.RevealInExplorer(t.DestPath())
			return
		}
	}
}

func (r *Root) PickSaveDir() {
	if r.pickFolder == nil {
		return
	}
	pick := r.pickFolder
	go func() {
		if dir, ok := pick(); ok && dir != "" {
			r.publish(func() {
				r.settings.SaveDir = dir
				if r.saveSettings != nil {
					r.saveSettings(r.settings)
				}
			})
		}
	}()
}

func (r *Root) SetProxyFromClipboard() {
	if r.readClipboard == nil {
		return
	}
	text := strings.TrimSpace(r.readClipboard())
	if text == "" {
		return
	}
	r.settings.ProxyURL = text
	if r.saveSettings != nil {
		r.saveSettings(r.settings)
	}
	r.changed()
}

func (r *Root) ClearProxy() {
	r.settings.ProxyURL = ""
	if r.saveSettings != nil {
		r.saveSettings(r.settings)
	}
	r.changed()
}

func (r *Root) StartTick() {
	if r.tickRunning {
		return
	}
	r.tickRunning = true
	go func() {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				var keep bool
				done := make(chan struct{})
				r.publish(func() {
					r.runtime.TickAll(200)
					if r.runtime.SyncInto(r.tasks) {
						r.Persist()
					}
					var n int
					for _, t := range r.tasks {
						if t.Status.IsActive() {
							n++
						}
					}
					if n > 0 {
						speed := core.FmtSpeed(r.runtime.TotalSpeed())
						r.status = core.Bilingual(func(l core.Language) string { return view.TrStatusSpeed(l, speed, n) })
					}
					keep = n > 0 || r.runtime.ActiveCount() > 0
					if !keep {
						r.tickRunning = false
					}
					close(done)
				})
				select {
				case <-done:
				case <-r.ctx.Done():
					return
				}
				if !keep {
					return
				}
			}
		}
	}()
}

func (r *Root) StartClipboardWatch() {
	if r.clipRunning {
		return
	}
	r.clipRunning = true
	go func() {
		ticker := time.NewTicker(900 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				r.publish(func() {
					r.CheckClipboardOnce()
				})
			}
		}
	}()
}

func (r *Root) CheckClipboardOnce() {
	if !r.settings.WatchClipboard || r.readClipboard == nil {
		return
	}
	trimmed := strings.TrimSpace(r.readClipboard())
	if trimmed == "" || trimmed == r.lastClipboard {
		return
	}
	r.lastClipboard = trimmed
	urls := CollectDownloadableURLs(trimmed)
	if len(urls) == 0 {
		return
	}
	if strings.TrimSpace(r.urlInput) == trimmed {
		return
	}
	if ClipboardURLsAreKnown(r.tasks, urls) {
		return
	}
	r.clipHint = trimmed
}

func (r *Root) AcceptClipHint() {
	if r.clipHint == "" {
		return
	}
	raw := r.clipHint
	r.clipHint = ""
	r.AddURLs(raw)
}

func (r *Root) DismissClipHint() {
	r.clipHint = ""
	r.changed()
}

func (r *Root) Render(c *ui.Context) {
	r.shell.Language = r.language
	r.shell.View = r.activeView
	r.shell.Version = core.Version
	r.shell.UpdateAttention = r.updateStatus.WantsAttention()
	r.shell.UpdateChecking = r.updateChecking
	r.shell.URLInput = r.urlInput
	r.shell.ClipHint = r.clipHint
	r.shell.StatusText = r.status.Get(r.language)
	r.shell.Tasks = r.tasks
	r.shell.Speeds = r.runtime.Speeds()
	r.shell.InFlightPaused = r.runtime.InFlightPaused()
	r.shell.Selected = r.selectedTasks
	r.shell.InspectorTaskID = r.inspectorTask
	r.shell.Settings = r.settings

	r.shell.Render(c, view.ShellActions{
		Navigate: func(v view.View) {
			r.activeView = v
			r.changed()
		},
		ToggleLanguage:   r.ToggleLanguage,
		OpenUpdateDialog: r.OpenUpdateDialog,
		SetURLInput: func(val string) {
			r.urlInput = val
			r.changed()
		},
		SubmitURL:             r.SubmitURL,
		PasteClipboard:        r.PasteClipboard,
		AcceptClipHint:        r.AcceptClipHint,
		DismissClipHint:       r.DismissClipHint,
		ToggleSelectTask:      r.ToggleSelectTask,
		SelectAllVisible:      r.SelectAllVisible,
		ToggleSelectAll:       r.ToggleSelectAllVisible,
		ClearSelection:        r.ClearSelection,
		ToggleInspector:       r.ToggleInspector,
		CloseInspector:        r.CloseInspector,
		PauseTask:             r.PauseTask,
		ResumeTask:            r.ResumeTask,
		OpenTask:              r.OpenTask,
		RevealTask:            r.RevealTask,
		RevealTaskFile:        r.RevealTaskFile,
		RequestRemoveTask:     r.RequestRemoveTask,
		PauseAll:              r.PauseAll,
		ResumeAll:             r.ResumeAll,
		RequestClearDone:      r.RequestClearDone,
		PauseSelected:         r.PauseSelected,
		ResumeSelected:        r.ResumeSelected,
		CopySelectedURLs:      r.CopySelectedURLs,
		RequestRemoveSelected: r.RequestRemoveSelected,
		CopyText:              r.CopyText,
		PickSaveDir:           r.PickSaveDir,
		SetMaxConcurrent: func(v uint32) {
			r.settings.MaxConcurrent = v
			if r.saveSettings != nil {
				r.saveSettings(r.settings)
			}
			r.PumpQueue()
			r.changed()
		},
		SetConnections: func(v uint32) {
			r.settings.Connections = v
			if r.saveSettings != nil {
				r.saveSettings(r.settings)
			}
			r.changed()
		},
		SetDownloadLimitKiB: func(v uint32) {
			r.settings.DownloadLimitBps = uint64(v) * 1024
			r.limiter.SetLimit(r.settings.DownloadLimitBps)
			if r.saveSettings != nil {
				r.saveSettings(r.settings)
			}
			r.changed()
		},
		SetProxyFromClipboard: r.SetProxyFromClipboard,
		ClearProxy:            r.ClearProxy,
		ToggleWatchClipboard: func() {
			r.settings.WatchClipboard = !r.settings.WatchClipboard
			if r.saveSettings != nil {
				r.saveSettings(r.settings)
			}
			r.changed()
		},
		ToggleAutoCheckUpdate: func() {
			r.settings.AutoCheckUpdates = !r.settings.AutoCheckUpdates
			if r.saveSettings != nil {
				r.saveSettings(r.settings)
			}
			r.changed()
		},
		CheckForUpdatesManual: r.CheckForUpdatesManual,
	})

	if r.pendingConfirm != nil {
		pc := r.pendingConfirm
		r.confirmDialog.Open = true
		r.confirmDialog.Language = r.language
		r.confirmDialog.Kind = pc.Kind
		r.confirmDialog.Filename = pc.Filename
		r.confirmDialog.Count = pc.Count
		r.confirmDialog.Names = nil
		r.confirmDialog.Extra = 0
		switch pc.Kind {
		case view.ConfirmAddURLs:
			rawNames := make([]string, len(pc.URLs))
			for i, u := range pc.URLs {
				rawNames[i] = view.PreviewNameForURL(u)
			}
			r.confirmDialog.Names, r.confirmDialog.Extra = view.BulkPreview(rawNames)
		case view.ConfirmAddCaptures:
			rawNames := make([]string, len(pc.Jobs))
			for i, j := range pc.Jobs {
				rawNames[i] = view.PreviewNameForJob(j)
			}
			r.confirmDialog.Names, r.confirmDialog.Extra = view.BulkPreview(rawNames)
		}
		r.confirmDialog.Render(c, view.ConfirmDialogActions{
			Cancel:  r.DismissConfirm,
			Confirm: r.ConfirmPending,
		})
		return
	}

	if r.showUpdateDialog {
		status := r.updateStatus
		r.updateLiveMu.Lock()
		if r.updateLiveProgress != nil {
			status.Progress = *r.updateLiveProgress
		}
		r.updateLiveMu.Unlock()
		var activeCount int
		for _, t := range r.tasks {
			if t.Status.IsActive() {
				activeCount++
			}
		}
		ud := view.UpdateDialog{
			Open:            true,
			Language:        r.language,
			Status:          status,
			ActiveTaskCount: activeCount,
		}
		ud.Render(c, view.UpdateDialogActions{
			Dismiss:     r.DismissUpdateDialog,
			SkipVersion: r.SkipThisUpdateVersion,
			OpenRelease: func(u string) { _ = platform.OpenURL(u) },
			Primary: func() {
				switch status.Kind {
				case core.UpdateAvailable, core.UpdateError:
					r.StartUpdateDownload()
				case core.UpdateDownloaded:
					r.ApplyUpdateNow()
				}
			},
		})
	}
}

func ShouldConfirmBulk(count int) bool {
	return count >= BulkAddThreshold
}

func CollectDownloadableURLs(raw string) []string {
	var out []string
	for _, u := range core.ExtractURLs(raw) {
		if core.DetectProtocol(u) != core.ProtocolUnknown {
			out = append(out, u)
		}
	}
	return out
}

func StatusAfterEnginePause(pauseStillWanted bool) core.TaskStatus {
	if pauseStillWanted {
		return core.StatusPaused
	}
	return core.StatusQueued
}

// TransferDir 提取 QuickGet 自己创建的百度转存目录（形如 /QuickGet/tmp/<随机目录>/<文件> 或旧版 /QuickGet/.tmp/...）。
func TransferDir(path string) (string, bool) {
	for _, marker := range []string{"/QuickGet/tmp/", "/QuickGet/.tmp/"} {
		rest, ok := strings.CutPrefix(path, marker)
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rest, "/")
		if name == "" {
			continue
		}
		return marker + name, true
	}
	return "", false
}

func ClipboardURLsAreKnown(tasks []core.Task, urls []string) bool {
	for _, u := range urls {
		id := core.URLIdentity(u)
		found := false
		for _, t := range tasks {
			if core.URLIdentity(t.URL) == id {
				if t.Status != core.StatusCompleted {
					found = true
					break
				}
				if _, err := os.Stat(t.DestPath()); err == nil {
					found = true
					break
				}
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func LeftoverPathsForRemove(task core.Task, meta *core.LiveMeta) []string {
	if meta != nil {
		snap := meta.Snapshot()
		if snap.Filename != "" {
			task.Filename = snap.Filename
		}
		if len(snap.Files) > 0 {
			task.Files = snap.Files
		}
		if snap.OutputDir != "" {
			task.OutputDir = snap.OutputDir
		}
	}
	return task.LeftoverPaths()
}
