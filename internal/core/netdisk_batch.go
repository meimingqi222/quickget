package core

// 网盘多文件 / 文件夹聚合任务的 Manifest 持久化与「边扫边下」滑动窗口批量下载引擎。
//
// 面向海量文件分享（数百至数万文件）的核心保障：
//   1. 全量文件清单写入侧车文件 `<AppDir>/manifests/<taskID>.json`，`tasks.json` 只存聚合摘要和
//      有限预览条目，避免数千文件拖垮主列表持久化与 UI 渲染；
//   2. 「边扫边下」双池并发：8 并发扫描池持续发现子目录文件并实时注入队列，3 并发下载池在
//      第 1 秒发现首批文件后立刻开工，无需干等全部目录扫完；扫描完成后落盘完整 Manifest，
//      后续暂停/重启直接秒级续传不重扫；
//   3. 滑动窗口按需换链（每次仅提前为未来 40 个文件请求 sharedownload），单文件遇 403/过期时
//      单独重换新鲜直链并借 `.part`/`.qg.json` 原地断点续传，彻底解决 8 小时直链过期问题；
//   4. 单文件故障隔离：个别文件失败不阻断其余文件，重试时自动校验磁盘秒级跳过已完成文件。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	netdiskLargeFileWorkers   = 3
	netdiskMaxFileWorkers     = 12
	netdiskLargeFileThreshold = 8 * 1024 * 1024
	netdiskResolveWindowSize  = 100
	netdiskPrefetchLowWater   = 25
	netdiskManifestPreviewMax = 200
)

type NetdiskManifestItem struct {
	FsID       string `json:"fs_id"`
	RelPath    string `json:"rel_path"`
	Name       string `json:"name"`
	ServerPath string `json:"server_path,omitempty"`
	Size       uint64 `json:"size"`
	MD5        string `json:"md5,omitempty"`
	Status     string `json:"status"` // pending / downloading / completed / failed
	Downloaded uint64 `json:"downloaded,omitempty"`
	Error      string `json:"error,omitempty"`
}

type NetdiskManifest struct {
	ShareID    string                `json:"share_id,omitempty"`
	UK         string                `json:"uk,omitempty"`
	Meta       map[string]string     `json:"meta,omitempty"`
	RootName   string                `json:"root_name"`
	Incomplete bool                  `json:"incomplete,omitempty"`
	Items      []NetdiskManifestItem `json:"items"`
}

func (m *NetdiskManifest) sessionHint() map[string]string {
	out := make(map[string]string, len(m.Meta)+2)
	for k, v := range m.Meta {
		if k != "" && v != "" {
			out[k] = v
		}
	}
	if m.ShareID != "" {
		out["share_id"] = m.ShareID
	}
	if m.UK != "" {
		out["uk"] = m.UK
	}
	return out
}

// NetdiskManifestPath 返回指定任务的侧车 Manifest 路径。
func NetdiskManifestPath(taskID string) (string, bool) {
	dir, ok := AppDir()
	if !ok || strings.TrimSpace(taskID) == "" {
		return "", false
	}
	return filepath.Join(dir, "manifests", taskID+".json"), true
}

func LoadNetdiskManifest(path string) (*NetdiskManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m NetdiskManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

func SaveNetdiskManifest(path string, m *NetdiskManifest) error {
	if path == "" || m == nil {
		return nil
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return AtomicWrite(path, data)
}

func RemoveNetdiskManifest(path string) {
	if strings.TrimSpace(path) != "" {
		_ = os.Remove(path)
	}
}

// ManifestFromEnumResult 把枚举结果转换成可持久化的 Manifest。
func ManifestFromEnumResult(res *ShareEnumResult) *NetdiskManifest {
	items := make([]NetdiskManifestItem, len(res.Files))
	for i, f := range res.Files {
		items[i] = NetdiskManifestItem{
			FsID:       f.FsID,
			RelPath:    f.RelPath,
			Name:       f.Name,
			ServerPath: f.ServerPath,
			Size:       f.Size,
			MD5:        f.MD5,
			Status:     "pending",
		}
	}
	return &NetdiskManifest{
		ShareID:  res.ShareID,
		UK:       res.UK,
		Meta:     res.SessionHint(),
		RootName: res.RootName,
		Items:    items,
	}
}

// ManifestPreviewFiles 生成用于 Task.Files 展示的精简预览清单（失败与下载中优先，限制上限防 UI 卡顿）。
func ManifestPreviewFiles(items []NetdiskManifestItem, limit int) []TaskFile {
	return manifestPreviewFiles(items, limit, nil)
}

func manifestPreviewFiles(items []NetdiskManifestItem, limit int, inFlight map[int]*LiveProgress) []TaskFile {
	if limit <= 0 {
		limit = netdiskManifestPreviewMax
	}
	if len(items) == 0 {
		return nil
	}
	n := min(len(items), limit)
	out := make([]TaskFile, 0, n)
	appendMatching := func(wantStatus string) {
		for i, it := range items {
			if len(out) >= limit {
				return
			}
			if it.Status != wantStatus {
				continue
			}
			size, dl := it.Size, it.Downloaded
			if live := inFlight[i]; it.Status == "downloading" && live != nil {
				dl = live.Downloaded()
				if size == 0 {
					size = live.Total()
				}
			} else if it.Status == "completed" && it.Size > 0 {
				dl = it.Size
			}
			out = append(out, TaskFile{Path: it.RelPath, Size: size, Downloaded: dl, Status: it.Status})
		}
	}
	appendMatching("downloading")
	appendMatching("failed")
	appendMatching("completed")
	appendMatching("pending")
	if len(out) < n {
		for _, it := range items {
			if len(out) >= limit {
				break
			}
			if it.Status != "failed" && it.Status != "downloading" && it.Status != "pending" && it.Status != "completed" {
				out = append(out, TaskFile{Path: it.RelPath, Size: it.Size, Downloaded: it.Downloaded, Status: it.Status})
			}
		}
	}
	return out
}

// DownloadNetdiskBatch 执行多文件/文件夹网盘聚合任务（支持边扫边下与完整 Manifest 秒级续传）。
func DownloadNetdiskBatch(task *Task, ua string, progress *LiveProgress, ctrl *Control, meta *LiveMeta, limiter *DownloadLimiter, proxy string) JobOutcome {
	if ctrl.Interrupted() {
		return FromInterrupt(ctrl, progress.Downloaded(), progress.Total())
	}
	if task.Netdisk == nil {
		return Failed("网盘聚合任务缺少元数据")
	}
	nd := task.Netdisk
	outDir := task.DestPath()
	if outDir == "" {
		return Failed("保存目录为空")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return Failed(fmt.Sprintf("无法创建目录：%v", err))
	}

	apiUA := ua
	if apiUA == "" {
		apiUA = DefaultUA()
	}
	if limiter == nil {
		limiter = NewDownloadLimiter(0)
	}

	manifestPath := nd.ManifestPath
	if manifestPath == "" {
		if p, ok := NetdiskManifestPath(task.ID); ok {
			manifestPath = p
			nd.ManifestPath = p
		}
	}

	var sekeyPtr *string
	if strings.TrimSpace(nd.Sekey) != "" {
		sk := nd.Sekey
		sekeyPtr = &sk
	}
	ndReq := NetdiskRequest{
		Provider:       nd.Provider,
		ShareURL:       nd.ShareURL,
		Dir:            nd.Dir,
		Sekey:          sekeyPtr,
		JSToken:        nd.JSToken,
		BaiduSignature: nd.BaiduSignature,
	}

	provider, ok := FindProvider(nd.Provider, nd.ShareURL)
	if !ok {
		return Failed("未找到支持该网盘链接的插件")
	}
	streamProvider, hasStream := provider.(ShareStreamProvider)
	batchProvider, hasBatch := provider.(ShareBatchProvider)

	var manifest *NetdiskManifest
	var sess *ShareEnumResult
	needStreamScan := false
	initialResolved := make(map[string]ResolvedFile)

	if manifestPath != "" {
		if loaded, err := LoadNetdiskManifest(manifestPath); err == nil && len(loaded.Items) > 0 && !loaded.Incomplete {
			manifest = loaded
		}
	}

	if manifest == nil {
		if hasStream {
			var probed *ShareEnumResult
			if nd.InitialSession != nil {
				probed = nd.InitialSession
				nd.InitialSession = nil
			} else {
				// 一级能力：轻量顶层探测（<1s）后立刻启动「边扫边下」双池并发。
				for attempt := 0; ; attempt++ {
					var err error
					probed, err = streamProvider.ProbeRoot(ctrl.Context(), ndReq, task.Cookies, apiUA)
					if err == nil {
						break
					}
					if ctrl.Interrupted() {
						return FromInterrupt(ctrl, progress.Downloaded(), progress.Total())
					}
					ce := asCaptchaError(err)
					if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
						return FailedCause(fmt.Errorf("探测网盘目录失败：%w", err))
					}
					if err := applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq); err != nil {
						return Failed(err.Error())
					}
				}
			}
			sess = probed
			manifest = &NetdiskManifest{
				ShareID:    probed.ShareID,
				UK:         probed.UK,
				Meta:       probed.SessionHint(),
				RootName:   probed.RootName,
				Incomplete: true,
			}
			needStreamScan = true
		} else if hasBatch {
			// 二级能力：全量枚举后按滑动窗口分批换链。
			var res *ShareEnumResult
			for attempt := 0; ; attempt++ {
				var err error
				res, err = batchProvider.Enumerate(ctrl.Context(), ndReq, task.Cookies, apiUA, nil)
				if err == nil {
					break
				}
				if ctrl.Interrupted() {
					return FromInterrupt(ctrl, progress.Downloaded(), progress.Total())
				}
				ce := asCaptchaError(err)
				if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
					return FailedCause(fmt.Errorf("枚举网盘目录失败：%w", err))
				}
				if err := applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq); err != nil {
					return Failed(err.Error())
				}
			}
			sess = res
			manifest = ManifestFromEnumResult(res)
			for _, f := range res.Files {
				if f.FsID != "" && f.Dlink != "" {
					initialResolved[f.FsID] = ResolvedFile{
						Dlink:        f.Dlink,
						Filename:     f.Name,
						Size:         f.Size,
						FsID:         f.FsID,
						RelPath:      f.RelPath,
						NeedsCookies: true,
						ExpiresAt:    f.ExpiresAt,
					}
				}
			}
		} else {
			// 三级能力（最简插件仅实现 ShareProvider.Resolve）：一次性解析后复用聚合下载引擎。
			var files []ResolvedFile
			for attempt := 0; ; attempt++ {
				var err error
				files, err = provider.Resolve(ndReq, task.Cookies, apiUA)
				if err == nil {
					break
				}
				if ctrl.Interrupted() {
					return FromInterrupt(ctrl, progress.Downloaded(), progress.Total())
				}
				ce := asCaptchaError(err)
				if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
					return FailedCause(fmt.Errorf("解析网盘分享失败：%w", err))
				}
				if err := applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq); err != nil {
					return Failed(err.Error())
				}
			}
			items := make([]NetdiskManifestItem, 0, len(files))
			for i, f := range files {
				fid := f.FsID
				if fid == "" {
					fid = fmt.Sprintf("idx-%d", i)
					f.FsID = fid
				}
				rel := f.EffectiveRelPath()
				items = append(items, NetdiskManifestItem{
					FsID:    fid,
					RelPath: rel,
					Name:    f.Filename,
					Size:    f.Size,
					Status:  "pending",
				})
				initialResolved[fid] = f
			}
			manifest = &NetdiskManifest{
				RootName: task.Filename,
				Items:    items,
			}
		}
	} else if hasStream {
		// 已有完整 Manifest：跳过目录重扫，直接重建轻量会话。
		for attempt := 0; ; attempt++ {
			var err error
			sess, err = streamProvider.PrepareSession(ctrl.Context(), ndReq, task.Cookies, apiUA, manifest.sessionHint())
			if err == nil {
				break
			}
			if ctrl.Interrupted() {
				return FromInterrupt(ctrl, progress.Downloaded(), progress.Total())
			}
			ce := asCaptchaError(err)
			if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
				return FailedCause(fmt.Errorf("刷新网盘会话失败：%w", err))
			}
			if err := applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq); err != nil {
				return Failed(err.Error())
			}
		}
		if manifest.ShareID == "" {
			manifest.ShareID = sess.ShareID
		}
		if manifest.UK == "" {
			manifest.UK = sess.UK
		}
		if hint := sess.SessionHint(); len(hint) > 0 {
			manifest.Meta = hint
		}
	} else if hasBatch {
		// 未实现 PrepareSession 的二级插件：重建会话回退到 Enumerate。
		for attempt := 0; ; attempt++ {
			var err error
			sess, err = batchProvider.Enumerate(ctrl.Context(), ndReq, task.Cookies, apiUA, nil)
			if err == nil {
				break
			}
			if ctrl.Interrupted() {
				return FromInterrupt(ctrl, progress.Downloaded(), progress.Total())
			}
			ce := asCaptchaError(err)
			if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
				return FailedCause(fmt.Errorf("刷新网盘会话失败：%w", err))
			}
			if err := applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq); err != nil {
				return Failed(err.Error())
			}
		}
	}

	var stateMu sync.Mutex
	queueCond := sync.NewCond(&stateMu)
	var pendingIdx []int
	headPos := 0
	taken := make(map[int]bool)
	activeTotal := 0
	activeLarge := 0
	scanDone := !needStreamScan
	var scanErr error

	inFlight := make(map[int]*LiveProgress)
	dlinkCache := make(map[string]ResolvedFile, len(initialResolved))
	var transferMu sync.Mutex
	transferRef := make(map[string]int)
	trackedTransfer := make(map[string]string)
	transferDirOf := func(p string) string {
		p = strings.TrimSpace(p)
		if strings.HasPrefix(p, "/QuickGet/tmp/") {
			rest := strings.TrimPrefix(p, "/QuickGet/tmp/")
			if slash := strings.IndexByte(rest, '/'); slash > 0 {
				return "/QuickGet/tmp/" + rest[:slash]
			}
		}
		return p
	}
	trackTransferPath := func(fsID, transferPath string) {
		if transferPath == "" || fsID == "" {
			return
		}
		dir := transferDirOf(transferPath)
		transferMu.Lock()
		if _, exists := trackedTransfer[fsID]; !exists {
			trackedTransfer[fsID] = dir
			transferRef[dir]++
		}
		transferMu.Unlock()
	}
	releaseTransferPath := func(fsID string) {
		if fsID == "" || task.Cookies == "" {
			return
		}
		var dirToClean string
		transferMu.Lock()
		if dir, ok := trackedTransfer[fsID]; ok {
			delete(trackedTransfer, fsID)
			if transferRef[dir] > 0 {
				transferRef[dir]--
			}
			if transferRef[dir] == 0 {
				delete(transferRef, dir)
				dirToClean = dir
			}
		}
		transferMu.Unlock()
		if dirToClean != "" {
			go func(p, ck string) {
				_ = CleanupProviderTransfers(nil, provider.ID(), nd.ShareURL, ck, []string{p})
			}(dirToClean, task.Cookies)
		}
	}
	for k, v := range initialResolved {
		dlinkCache[k] = v
		if v.TransferPath != "" {
			trackTransferPath(k, v.TransferPath)
		}
	}
	var dlinkMu sync.Mutex
	var sessionMu sync.Mutex
	seenFsID := make(map[string]bool)

	var dirCacheMu sync.Mutex
	createdDirs := map[string]bool{outDir: true}
	ensureDir := func(dir string) error {
		dirCacheMu.Lock()
		ok := createdDirs[dir]
		dirCacheMu.Unlock()
		if ok {
			return nil
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		dirCacheMu.Lock()
		createdDirs[dir] = true
		dirCacheMu.Unlock()
		return nil
	}

	var spaceCheckMu sync.Mutex
	var lastSpaceCheck int64
	checkBatchDiskSpace := func() error {
		now := time.Now().Unix()
		spaceCheckMu.Lock()
		if now-lastSpaceCheck < 5 {
			spaceCheckMu.Unlock()
			return nil
		}
		lastSpaceCheck = now
		spaceCheckMu.Unlock()
		return CheckSpace(outDir, 0)
	}

	// 监听暂停/取消信号，立即唤醒阻塞等待新文件的下载 Worker。
	stopCtrlWatch := make(chan struct{})
	defer close(stopCtrlWatch)
	go func() {
		select {
		case <-ctrl.Context().Done():
			stateMu.Lock()
			queueCond.Broadcast()
			stateMu.Unlock()
		case <-stopCtrlWatch:
		}
	}()

	var totalBytes uint64
	var completedBytes uint64
	var completedCount int
	var failedCount int
	manifestDirty := false

	// 若是续传完整 Manifest，启动前先对账磁盘跳过已完成文件。
	if !needStreamScan {
		for i := range manifest.Items {
			it := &manifest.Items[i]
			seenFsID[it.FsID] = true
			totalBytes += it.Size
			rel, ok := safeRelative(it.RelPath)
			if !ok {
				it.Status = "failed"
				it.Error = "非法文件路径"
				failedCount++
				continue
			}
			dest := filepath.Join(outDir, rel)
			if info, err := os.Stat(dest); err == nil && !info.IsDir() {
				if it.Size == 0 || uint64(info.Size()) == it.Size {
					it.Status = "completed"
					it.Downloaded = uint64(info.Size())
					it.Error = ""
					if it.Size > 0 {
						completedBytes += it.Size
					} else {
						completedBytes += it.Downloaded
					}
					completedCount++
					continue
				}
			}
			it.Status = "pending"
			it.Error = ""
			it.Downloaded = 0
			pendingIdx = append(pendingIdx, i)
		}
	}

	progress.SetTotal(totalBytes)
	progress.Reset(completedBytes)
	meta.SetOutputDir(outDir)
	meta.SetBatchStats(len(manifest.Items), completedCount, failedCount, needStreamScan)
	meta.SetFiles(ManifestPreviewFiles(manifest.Items, netdiskManifestPreviewMax))
	if !needStreamScan {
		_ = SaveNetdiskManifest(manifestPath, manifest)
	}

	if !needStreamScan && len(pendingIdx) == 0 {
		if failedCount > 0 {
			return Failed(fmt.Sprintf("共 %d 个文件路径非法或失败", failedCount))
		}
		return Completed(totalBytes, outDir)
	}

	recalcProgress := func() (done uint64, total uint64, comp int, fail int, totalFiles int, scanning bool) {
		stateMu.Lock()
		defer stateMu.Unlock()
		totalFiles = len(manifest.Items)
		total = totalBytes
		done = completedBytes
		comp = completedCount
		fail = failedCount
		scanning = !scanDone
		for _, p := range inFlight {
			done += p.Downloaded()
		}
		return
	}

	// 后台定时刷进度 & 节流落盘 Manifest（锁外序列化写盘）。
	stopSync := make(chan struct{})
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		ticks := 0
		for {
			select {
			case <-stopSync:
				return
			case <-ticker.C:
				done, total, comp, fail, totalFiles, scanning := recalcProgress()
				progress.SetTotal(total)
				progress.SetDownloaded(done)
				ticks++
				if ticks%3 == 0 {
					stateMu.Lock()
					preview := manifestPreviewFiles(manifest.Items, netdiskManifestPreviewMax, inFlight)
					stateMu.Unlock()
					meta.SetBatchStats(totalFiles, comp, fail, scanning)
					meta.SetFiles(preview)
				}
				if ticks%15 == 0 {
					var snapManifest *NetdiskManifest
					stateMu.Lock()
					if manifestDirty && len(manifest.Items) > 0 {
						itemsCopy := append([]NetdiskManifestItem(nil), manifest.Items...)
						cp := *manifest
						cp.Items = itemsCopy
						snapManifest = &cp
						manifestDirty = false
					}
					stateMu.Unlock()
					if snapManifest != nil {
						_ = SaveNetdiskManifest(manifestPath, snapManifest)
					}
				}
			}
		}
	}()

	// 若需流式扫描，后台立即启动扫描池，每发现一批新文件实时入队并唤醒下载 Worker！
	var scanWg sync.WaitGroup
	if needStreamScan && hasStream {
		scanWg.Add(1)
		go func() {
			defer scanWg.Done()
			var err error
			for attempt := 0; ; attempt++ {
				err = streamProvider.StreamEnumerate(ctrl.Context(), sess, ndReq, apiUA, func(batch []ShareEnumItem) {
					stateMu.Lock()
					addedPending := 0
					for _, f := range batch {
						if f.FsID == "" || seenFsID[f.FsID] {
							continue
						}
						seenFsID[f.FsID] = true
						item := NetdiskManifestItem{
							FsID:       f.FsID,
							RelPath:    f.RelPath,
							Name:       f.Name,
							ServerPath: f.ServerPath,
							Size:       f.Size,
							MD5:        f.MD5,
							Status:     "pending",
						}
						// 顺带缓存流式枚举带回的直链，免去二次换链；是否附带 Cookie 由插件 DownloadOptions 策略裁决。
						if f.Dlink != "" {
							dlinkMu.Lock()
							dlinkCache[f.FsID] = ResolvedFile{
								Dlink:        f.Dlink,
								Filename:     f.Name,
								Size:         f.Size,
								FsID:         f.FsID,
								RelPath:      f.RelPath,
								NeedsCookies: true,
								ExpiresAt:    f.ExpiresAt,
							}
							dlinkMu.Unlock()
						}
						// 若本地已有完整成品（如之前暂停后重扫），秒级跳过。
						if rel, ok := safeRelative(item.RelPath); !ok {
							item.Status = "failed"
							item.Error = "非法文件路径"
							failedCount++
						} else if info, serr := os.Stat(filepath.Join(outDir, rel)); serr == nil && !info.IsDir() && (item.Size == 0 || uint64(info.Size()) == item.Size) {
							item.Status = "completed"
							item.Downloaded = uint64(info.Size())
							completedCount++
							if item.Size > 0 {
								completedBytes += item.Size
							} else {
								completedBytes += item.Downloaded
							}
						}
						idx := len(manifest.Items)
						manifest.Items = append(manifest.Items, item)
						totalBytes += item.Size
						manifestDirty = true
						if item.Status == "pending" {
							pendingIdx = append(pendingIdx, idx)
							addedPending++
						}
					}
					if addedPending > 0 {
						queueCond.Broadcast()
					}
					stateMu.Unlock()
				}, nil)
				if err == nil || ctrl.Interrupted() {
					break
				}
				ce := asCaptchaError(err)
				if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
					break
				}
				if applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq) != nil {
					break
				}
			}

			var snapManifest *NetdiskManifest
			stateMu.Lock()
			scanDone = true
			if err != nil {
				scanErr = err
			} else {
				manifest.Incomplete = false
			}
			manifestDirty = false
			itemsCopy := append([]NetdiskManifestItem(nil), manifest.Items...)
			cp := *manifest
			cp.Items = itemsCopy
			snapManifest = &cp
			queueCond.Broadcast()
			stateMu.Unlock()
			_ = SaveNetdiskManifest(manifestPath, snapManifest)
		}()
	}

	collectResolveBatchLocked := func(startItem ShareEnumItem, skipFsID string) []ShareEnumItem {
		batch := make([]ShareEnumItem, 0, netdiskResolveWindowSize)
		seen := make(map[string]bool, netdiskResolveWindowSize)
		if skipFsID != "" {
			batch = append(batch, startItem)
			seen[skipFsID] = true
		}
		now := time.Now().Unix()
		for pos := headPos; pos < len(pendingIdx) && len(batch) < netdiskResolveWindowSize; pos++ {
			idx := pendingIdx[pos]
			if taken[idx] {
				continue
			}
			cand := manifest.Items[idx]
			if cand.Status == "completed" || seen[cand.FsID] {
				continue
			}
			if rf, ok := dlinkCache[cand.FsID]; ok && rf.Dlink != "" && (rf.ExpiresAt == 0 || rf.ExpiresAt > now+300) {
				continue
			}
			seen[cand.FsID] = true
			batch = append(batch, ShareEnumItem{
				FsID:       cand.FsID,
				Name:       cand.Name,
				RelPath:    cand.RelPath,
				ServerPath: cand.ServerPath,
				Size:       cand.Size,
				MD5:        cand.MD5,
			})
		}
		return batch
	}

	var prefetchActive atomic.Bool
	maybePrefetchDlinks := func() {
		if !hasBatch || sess == nil || ctrl.Interrupted() {
			return
		}
		stateMu.Lock()
		dlinkMu.Lock()
		now := time.Now().Unix()
		cachedAhead := 0
		checked := 0
		needPrefetch := false
		for pos := headPos; pos < len(pendingIdx) && checked < netdiskResolveWindowSize; pos++ {
			idx := pendingIdx[pos]
			if taken[idx] {
				continue
			}
			cand := manifest.Items[idx]
			if cand.Status == "completed" {
				continue
			}
			checked++
			if rf, ok := dlinkCache[cand.FsID]; ok && rf.Dlink != "" && (rf.ExpiresAt == 0 || rf.ExpiresAt > now+300) {
				cachedAhead++
			} else if checked > netdiskPrefetchLowWater {
				needPrefetch = true
			}
		}
		if checked == 0 || cachedAhead >= netdiskPrefetchLowWater || (!needPrefetch && cachedAhead == checked) {
			dlinkMu.Unlock()
			stateMu.Unlock()
			return
		}
		batch := collectResolveBatchLocked(ShareEnumItem{}, "")
		dlinkMu.Unlock()
		stateMu.Unlock()

		if len(batch) == 0 || !prefetchActive.CompareAndSwap(false, true) {
			return
		}
		go func(items []ShareEnumItem) {
			defer prefetchActive.Store(false)
			if ctrl.Interrupted() {
				return
			}
			sessionMu.Lock()
			resolved, err := batchProvider.ResolveBatch(ctrl.Context(), sess, items, apiUA)
			sessionMu.Unlock()
			if err != nil {
				// 后台预取遇任何错误（含验证码挑战）静默跳过，由前台换链同步处理。
				return
			}
			dlinkMu.Lock()
			for _, rf := range resolved {
				if rf.FsID != "" && rf.Dlink != "" {
					dlinkCache[rf.FsID] = rf
					if rf.TransferPath != "" {
						trackTransferPath(rf.FsID, rf.TransferPath)
					}
				}
			}
			dlinkMu.Unlock()
		}(batch)
	}

	// 按需换链：当缓存中没有当前文件的有效直链时，顺带把队列接下来的最多 netdiskResolveWindowSize 个未缓存文件一并批量换链。
	getFreshDlink := func(itemIdx int, forceRefresh bool) (ResolvedFile, error) {
		stateMu.Lock()
		target := manifest.Items[itemIdx]
		stateMu.Unlock()

		now := time.Now().Unix()
		if !forceRefresh {
			dlinkMu.Lock()
			if rf, ok := dlinkCache[target.FsID]; ok && rf.Dlink != "" && (rf.ExpiresAt == 0 || rf.ExpiresAt > now+180) {
				dlinkMu.Unlock()
				maybePrefetchDlinks()
				return rf, nil
			}
			dlinkMu.Unlock()
		}

		sessionMu.Lock()
		defer sessionMu.Unlock()

		if !forceRefresh {
			dlinkMu.Lock()
			if rf, ok := dlinkCache[target.FsID]; ok && rf.Dlink != "" && (rf.ExpiresAt == 0 || rf.ExpiresAt > time.Now().Unix()+180) {
				dlinkMu.Unlock()
				return rf, nil
			}
			dlinkMu.Unlock()
		}

		targetItem := ShareEnumItem{
			FsID:       target.FsID,
			Name:       target.Name,
			RelPath:    target.RelPath,
			ServerPath: target.ServerPath,
			Size:       target.Size,
			MD5:        target.MD5,
		}
		var batch []ShareEnumItem
		if forceRefresh {
			batch = []ShareEnumItem{targetItem}
		} else {
			stateMu.Lock()
			dlinkMu.Lock()
			batch = collectResolveBatchLocked(targetItem, target.FsID)
			dlinkMu.Unlock()
			stateMu.Unlock()
		}

		var resolved []ResolvedFile
		var err error
		for attempt := 0; ; attempt++ {
			if hasBatch && sess != nil {
				resolved, err = batchProvider.ResolveBatch(ctrl.Context(), sess, batch, apiUA)
			} else {
				fids := make([]string, 0, len(batch))
				for _, b := range batch {
					if b.FsID != "" {
						fids = append(fids, b.FsID)
					}
				}
				reqCopy := ndReq
				reqCopy.Fids = fids
				resolved, err = provider.Resolve(reqCopy, task.Cookies, apiUA)
			}
			if err == nil {
				break
			}
			ce := asCaptchaError(err)
			if ce == nil || task.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
				return ResolvedFile{}, err
			}
			if err := applyCaptchaAnswer(task.CaptchaHandler, ce, &ndReq); err != nil {
				return ResolvedFile{}, err
			}
			if sess != nil {
				if sess.Extra == nil {
					sess.Extra = map[string]string{}
				}
				sess.Extra["vcode"] = ndReq.Vcode
				sess.Extra["vcode_str"] = ndReq.VcodeStr
				sess.Extra["captcha_kind"] = ndReq.CaptchaKind
			}
		}
		dlinkMu.Lock()
		for _, rf := range resolved {
			if rf.FsID != "" && rf.Dlink != "" {
				dlinkCache[rf.FsID] = rf
				if rf.TransferPath != "" {
					trackTransferPath(rf.FsID, rf.TransferPath)
				}
			}
		}
		got, ok := dlinkCache[target.FsID]
		dlinkMu.Unlock()
		if !ok || got.Dlink == "" {
			if len(resolved) == 1 && resolved[0].Dlink != "" {
				return resolved[0], nil
			}
			return ResolvedFile{}, fmt.Errorf("换链结果中缺少文件 %s", target.Name)
		}
		return got, nil
	}

	downloadOne := func(itemIdx int) {
		stateMu.Lock()
		it := manifest.Items[itemIdx]
		rel, ok := safeRelative(it.RelPath)
		if !ok {
			manifest.Items[itemIdx].Status = "failed"
			manifest.Items[itemIdx].Error = "非法文件路径"
			failedCount++
			manifestDirty = true
			stateMu.Unlock()
			return
		}
		dest := filepath.Join(outDir, rel)
		subProg := NewLiveProgress(0, it.Size)
		manifest.Items[itemIdx].Status = "downloading"
		manifest.Items[itemIdx].Error = ""
		inFlight[itemIdx] = subProg
		stateMu.Unlock()

		defer func() {
			stateMu.Lock()
			delete(inFlight, itemIdx)
			stateMu.Unlock()
		}()

		if err := ensureDir(filepath.Dir(dest)); err != nil {
			stateMu.Lock()
			manifest.Items[itemIdx].Status = "failed"
			manifest.Items[itemIdx].Error = fmt.Sprintf("创建子目录失败：%v", err)
			failedCount++
			manifestDirty = true
			stateMu.Unlock()
			return
		}

		isSmall := it.Size > 0 && it.Size <= smallFileFastThreshold
		if isSmall {
			if err := checkBatchDiskSpace(); err != nil {
				stateMu.Lock()
				manifest.Items[itemIdx].Status = "failed"
				manifest.Items[itemIdx].Error = err.Error()
				failedCount++
				manifestDirty = true
				stateMu.Unlock()
				return
			}
		}

		var lastErr string
		interruptedOut := false
		defer func() {
			if !interruptedOut {
				releaseTransferPath(it.FsID)
			}
		}()

	downloadAttempts:
		for attempt := range 2 {
			if ctrl.Interrupted() {
				interruptedOut = true
				stateMu.Lock()
				manifest.Items[itemIdx].Status = "pending"
				manifest.Items[itemIdx].Downloaded = subProg.Downloaded()
				manifestDirty = true
				stateMu.Unlock()
				return
			}
			rf, err := getFreshDlink(itemIdx, attempt > 0)
			if err != nil {
				if ctrl.Interrupted() {
					interruptedOut = true
					stateMu.Lock()
					manifest.Items[itemIdx].Status = "pending"
					manifest.Items[itemIdx].Downloaded = subProg.Downloaded()
					manifestDirty = true
					stateMu.Unlock()
					return
				}
				lastErr = err.Error()
				if provider.ID() == "baidu" && !isTransientNetworkError(err) {
					break
				}
				continue
			}
			if rf.TransferPath != "" {
				trackTransferPath(it.FsID, rf.TransferPath)
			}
			subProg.Reset(0)
			subConn := SuggestedConnections(it.Size, task.Connections)
			part := dest + ".part"
			metaFile := dest + ".qg.json"
			dlOpts := ResolveDownloadOptions(provider, rf, task.Cookies, nd.ShareURL, apiUA)
			outcome := DownloadHTTP(HTTPJob{
				URL:              rf.Dlink,
				Dest:             dest,
				Part:             part,
				MetaPath:         metaFile,
				Connections:      subConn,
				UA:               dlOpts.UA,
				Referer:          dlOpts.Referer,
				Cookies:          dlOpts.Cookies,
				Progress:         subProg,
				Ctrl:             ctrl,
				MaxPartSize:      dlOpts.MaxPartSize,
				Limiter:          limiter,
				Proxy:            proxy,
				ExpectedSize:     it.Size,
				SkipDiskCheck:    isSmall,
				FastFinalize:     isSmall,
				PreserveDestName: true,
			})
			switch outcome.Kind {
			case OutcomeCompleted:
				stateMu.Lock()
				manifest.Items[itemIdx].Status = "completed"
				manifest.Items[itemIdx].Downloaded = outcome.Size
				if manifest.Items[itemIdx].Size == 0 {
					manifest.Items[itemIdx].Size = outcome.Size
					totalBytes += outcome.Size
				}
				completedBytes += manifest.Items[itemIdx].Size
				completedCount++
				manifest.Items[itemIdx].Error = ""
				manifestDirty = true
				stateMu.Unlock()
				return
			case OutcomePaused, OutcomeCancelled:
				interruptedOut = true
				stateMu.Lock()
				manifest.Items[itemIdx].Status = "pending"
				manifest.Items[itemIdx].Downloaded = subProg.Downloaded()
				manifestDirty = true
				stateMu.Unlock()
				return
			case OutcomeFailed:
				lastErr = outcome.Error
				dlinkMu.Lock()
				delete(dlinkCache, it.FsID)
				dlinkMu.Unlock()
				if provider.ID() == "baidu" && !isTransientNetworkError(outcome.cause) {
					break downloadAttempts
				}
			}
		}

		stateMu.Lock()
		manifest.Items[itemIdx].Status = "failed"
		manifest.Items[itemIdx].Downloaded = subProg.Downloaded()
		manifest.Items[itemIdx].Error = lastErr
		failedCount++
		manifestDirty = true
		stateMu.Unlock()
	}

	isLargeItem := func(size uint64) bool {
		return size == 0 || size >= netdiskLargeFileThreshold
	}
	popNextPendingLocked := func() (idx int, large bool, ok bool) {
		for headPos < len(pendingIdx) && taken[pendingIdx[headPos]] {
			headPos++
		}
		for pos := headPos; pos < len(pendingIdx); pos++ {
			candIdx := pendingIdx[pos]
			if taken[candIdx] {
				continue
			}
			candLarge := isLargeItem(manifest.Items[candIdx].Size)
			if candLarge && activeLarge >= netdiskLargeFileWorkers {
				continue
			}
			taken[candIdx] = true
			if pos == headPos {
				headPos++
				for headPos < len(pendingIdx) && taken[pendingIdx[headPos]] {
					headPos++
				}
			}
			activeTotal++
			if candLarge {
				activeLarge++
			}
			return candIdx, candLarge, true
		}
		return 0, false, false
	}
	hasRemainingPendingLocked := func() bool {
		for pos := headPos; pos < len(pendingIdx); pos++ {
			if !taken[pendingIdx[pos]] {
				return true
			}
		}
		return false
	}

	// 启动自适应多并发下载池：大文件最多 3 并发防带宽争抢，小文件最高跑到 12 并发填满空闲槽位。
	var dlWg sync.WaitGroup
	for range netdiskMaxFileWorkers {
		dlWg.Add(1)
		go func() {
			defer dlWg.Done()
			for {
				stateMu.Lock()
				var idx int
				var large bool
				var ok bool
				for !ctrl.Interrupted() {
					idx, large, ok = popNextPendingLocked()
					if ok {
						break
					}
					if scanDone && !hasRemainingPendingLocked() {
						stateMu.Unlock()
						return
					}
					queueCond.Wait()
				}
				if !ok || ctrl.Interrupted() {
					if ok {
						activeTotal--
						if large {
							activeLarge--
						}
						queueCond.Broadcast()
					}
					stateMu.Unlock()
					return
				}
				stateMu.Unlock()

				downloadOne(idx)

				stateMu.Lock()
				activeTotal--
				if large {
					activeLarge--
				}
				queueCond.Broadcast()
				stateMu.Unlock()
			}
		}()
	}

	scanWg.Wait()
	dlWg.Wait()
	close(stopSync)
	<-syncDone

	// 终态同步与持久化。
	done, total, comp, fail, totalFiles, _ := recalcProgress()
	progress.SetTotal(total)
	progress.SetDownloaded(done)
	meta.SetBatchStats(totalFiles, comp, fail, false)
	meta.SetFiles(ManifestPreviewFiles(manifest.Items, netdiskManifestPreviewMax))
	if len(manifest.Items) > 0 {
		_ = SaveNetdiskManifest(manifestPath, manifest)
	}

	if ctrl.Interrupted() {
		return FromInterrupt(ctrl, done, total)
	}
	if scanErr != nil && totalFiles == 0 {
		return FailedCause(fmt.Errorf("扫描网盘目录失败：%w", scanErr))
	}
	if scanErr != nil {
		return FailedCause(fmt.Errorf("目录扫描中断（已完成 %d/%d，点击重试继续）：%w", comp, totalFiles, scanErr))
	}
	if fail > 0 {
		firstErr := firstManifestError(manifest.Items)
		msg := fmt.Sprintf("已完成 %d/%d，%d 个文件失败（点击重试可补下失败文件）", comp, totalFiles, fail)
		if firstErr != "" {
			msg += "：" + Truncate(firstErr, 80)
		}
		return Failed(msg)
	}
	if totalFiles == 0 {
		return Failed("分享里没有可下载的文件（空文件夹）")
	}
	return Completed(total, outDir)
}

func countManifestFailed(items []NetdiskManifestItem) int {
	n := 0
	for _, it := range items {
		if it.Status == "failed" {
			n++
		}
	}
	return n
}

func firstManifestError(items []NetdiskManifestItem) string {
	for _, it := range items {
		if it.Status == "failed" && it.Error != "" {
			return it.Error
		}
	}
	return ""
}
