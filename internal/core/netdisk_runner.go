package core

// 共享的网盘分享编排层，供桌面 GUI、CLI 与无头入口复用同一套探测、列表与下载逻辑。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
)

// NetdiskDownloadOptions 描述通过共享编排层直接下载一个网盘分享链接的参数。
type NetdiskDownloadOptions struct {
	SaveDir     string
	OutputName  string // 可选：单文件时覆盖文件名，文件夹时覆盖根目录名
	Connections uint32
	Cookies     string
	UA          string
	Proxy       string
	Limiter     *DownloadLimiter
	Progress    *LiveProgress
	Ctrl        *Control
	Meta        *LiveMeta
	OnStatus    func(string) // 可选：阶段提示（如账号档位、探测完成）
	// CaptchaHandler 在网盘要求图形验证码时调用，返回用户输入的答案。
	CaptchaHandler func(*CaptchaError) (string, error)
}

const maxCaptchaAttempts = 5

func asCaptchaError(err error) *CaptchaError {
	var ce *CaptchaError
	if errors.As(err, &ce) {
		return ce
	}
	return nil
}

// applyCaptchaAnswer 将交互入口返回的答案写回请求；nil handler 时保留原挑战。
func applyCaptchaAnswer(handler func(*CaptchaError) (string, error), ce *CaptchaError, req *NetdiskRequest) error {
	if handler == nil {
		return ce
	}
	answer, err := handler(ce)
	if err != nil {
		return err
	}
	answer = strings.TrimSpace(answer)
	if answer == "" {
		return errors.New("验证码不能为空")
	}
	req.Vcode = answer
	req.VcodeStr = ce.VcodeStr
	req.CaptchaKind = ce.Kind
	return nil
}

// ListNetdiskShare 枚举一个网盘分享链接下的全部叶子文件（不执行下载与转存）。
func ListNetdiskShare(
	ctx context.Context,
	provider ShareProvider,
	req NetdiskRequest,
	cookies, ua string,
	onProgress func(EnumProgress),
) (*ShareEnumResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if provider == nil {
		return nil, errors.New("未指定网盘插件")
	}
	if ua == "" {
		ua = DefaultUA()
	}
	cookies = strings.TrimSpace(cookies)
	if bp, ok := provider.(ShareBatchProvider); ok {
		return bp.Enumerate(ctx, req, cookies, ua, onProgress)
	}
	files, err := provider.Resolve(req, cookies, ua)
	if err != nil {
		return nil, err
	}
	items := make([]ShareEnumItem, 0, len(files))
	var total uint64
	for i, f := range files {
		fid := f.FsID
		if fid == "" {
			fid = fmt.Sprintf("%d", i+1)
		}
		items = append(items, ShareEnumItem{
			FsID:      fid,
			Name:      f.Filename,
			RelPath:   f.EffectiveRelPath(),
			Size:      f.Size,
			Dlink:     f.Dlink,
			ExpiresAt: f.ExpiresAt,
		})
		total += f.Size
	}
	rootName := ""
	if len(files) > 0 {
		rootName = files[0].Filename
	}
	return &ShareEnumResult{
		Provider:   provider.ID(),
		ShareURL:   req.ShareURL,
		RootName:   rootName,
		TotalSize:  total,
		Files:      items,
		SingleFile: len(items) == 1,
	}, nil
}

// BuildNetdiskBatchTask 构造一条标准的 ProtocolNetdisk 聚合任务（供 GUI 与 CLI 共用）。
func BuildNetdiskBatchTask(
	provider ShareProvider,
	req NetdiskRequest,
	rootName, saveDir string,
	connections uint32,
	cookies, ua string,
) Task {
	taskID := uuid.NewString()
	baseName := strings.TrimSpace(rootName)
	if baseName == "" {
		baseName = provider.DisplayName()
	}
	folderName, outDir := UniquePath(saveDir, baseName)
	manifestPath, _ := NetdiskManifestPath(taskID)
	var sekey string
	if req.Sekey != nil {
		sekey = strings.TrimSpace(*req.Sekey)
	}
	if connections == 0 {
		connections = 16
	}
	return Task{
		ID:          taskID,
		URL:         req.ShareURL,
		Filename:    folderName,
		SaveDir:     saveDir,
		Protocol:    ProtocolNetdisk,
		Status:      StatusQueued,
		Connections: connections,
		CreatedAt:   time.Now().Unix(),
		Referer:     req.ShareURL,
		Cookies:     cookies,
		UserAgent:   ua,
		OutputDir:   outDir,
		MaxPartSize: provider.MaxPartSize(),
		Netdisk: &NetdiskTaskMeta{
			Provider:       provider.ID(),
			ShareURL:       req.ShareURL,
			Dir:            req.Dir,
			Sekey:          sekey,
			JSToken:        req.JSToken,
			BaiduSignature: req.BaiduSignature,
			ManifestPath:   manifestPath,
			Scanning:       true,
		},
	}
}

// DownloadNetdiskShare 使用共享内核与插件体系完整执行一个网盘分享链接下载：
//   - 若为单文件：走单文件高速 HTTP 引擎，下完自动清理临时转存；
//   - 若为多文件/文件夹：走 DownloadNetdiskBatch（并发边扫边下 + 滑动窗口换链 + 失败隔离）。
func DownloadNetdiskShare(ctx context.Context, provider ShareProvider, req NetdiskRequest, opts NetdiskDownloadOptions) JobOutcome {
	if ctx == nil {
		ctx = context.Background()
	}
	if provider == nil {
		return Failed("未找到支持该链接的网盘插件")
	}
	if opts.Ctrl == nil {
		opts.Ctrl = NewControl()
	}
	if opts.Progress == nil {
		opts.Progress = NewLiveProgress(0, 0)
	}
	if opts.Meta == nil {
		opts.Meta = NewLiveMeta()
	}
	if opts.Limiter == nil {
		opts.Limiter = NewDownloadLimiter(0)
	}
	if opts.Connections == 0 {
		opts.Connections = 16
	}
	apiUA := opts.UA
	if apiUA == "" {
		apiUA = DefaultUA()
	}
	rawCookies := strings.TrimSpace(opts.Cookies)
	notify := func(msg string) {
		if opts.OnStatus != nil && msg != "" {
			opts.OnStatus(msg)
		}
	}

	if acct, err := provider.CheckLogin(rawCookies, apiUA); err == nil && acct.LoggedIn {
		if acct.Label != "" {
			notify(fmt.Sprintf("%s：已登录（%s）", provider.DisplayName(), acct.Label))
		} else {
			notify(fmt.Sprintf("%s：已登录", provider.DisplayName()))
		}
	}

	// 1. 支持流式探测的插件：先做 <1s 轻量顶层探测以区分单文件与多文件/文件夹。
	if sp, ok := provider.(ShareStreamProvider); ok {
		notify(fmt.Sprintf("%s：正在探测分享内容…", provider.DisplayName()))
		var probed *ShareEnumResult
		for attempt := 0; ; attempt++ {
			var err error
			probed, err = sp.ProbeRoot(ctx, req, rawCookies, apiUA)
			if err == nil {
				break
			}
			if opts.Ctrl.Interrupted() || ctx.Err() != nil {
				return FromInterrupt(opts.Ctrl, opts.Progress.Downloaded(), opts.Progress.Total())
			}
			ce := asCaptchaError(err)
			if ce == nil || opts.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
				return FailedCause(err)
			}
			if err := applyCaptchaAnswer(opts.CaptchaHandler, ce, &req); err != nil {
				return Failed(err.Error())
			}
		}
		if probed.IsSingleFile() {
			var files []ResolvedFile
			for attempt := 0; ; attempt++ {
				rerr := error(nil)
				files, rerr = sp.ResolveBatch(ctx, probed, probed.Files, apiUA)
				if rerr == nil {
					break
				}
				if opts.Ctrl.Interrupted() || ctx.Err() != nil {
					return FromInterrupt(opts.Ctrl, opts.Progress.Downloaded(), opts.Progress.Total())
				}
				ce := asCaptchaError(rerr)
				if ce == nil || opts.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
					return FailedCause(rerr)
				}
				if err := applyCaptchaAnswer(opts.CaptchaHandler, ce, &req); err != nil {
					return Failed(err.Error())
				}
				if probed.Extra == nil {
					probed.Extra = map[string]string{}
				}
				probed.Extra["vcode"] = req.Vcode
				probed.Extra["vcode_str"] = req.VcodeStr
				probed.Extra["captcha_kind"] = req.CaptchaKind
			}
			if len(files) == 0 {
				return Failed("分享里没有可下载的文件")
			}
			return downloadSingleResolvedFile(provider, req.ShareURL, files[0], rawCookies, apiUA, opts)
		}

		rootName := probed.RootName
		if strings.TrimSpace(opts.OutputName) != "" {
			rootName = strings.TrimSpace(opts.OutputName)
		}
		task := BuildNetdiskBatchTask(provider, req, rootName, opts.SaveDir, opts.Connections, rawCookies, apiUA)
		task.CaptchaHandler = opts.CaptchaHandler
		task.Netdisk.InitialSession = probed
		// CLI 侧一次性运行完后清理侧车 Manifest（暂停/中止时保留以便后续排查或续传）。
		outcome := DownloadNetdiskBatch(&task, apiUA, opts.Progress, opts.Ctrl, opts.Meta, opts.Limiter, opts.Proxy)
		if outcome.Kind == OutcomeCompleted && task.Netdisk != nil && task.Netdisk.ManifestPath != "" {
			RemoveNetdiskManifest(task.Netdisk.ManifestPath)
		}
		return outcome
	}

	// 2. 仅实现基础 ShareProvider / ShareBatchProvider 的插件：
	//    单文件走单文件 HTTP，多文件统一复用 DownloadNetdiskBatch 聚合下载。
	notify(fmt.Sprintf("%s：正在解析分享链接…", provider.DisplayName()))
	var files []ResolvedFile
	for attempt := 0; ; attempt++ {
		var err error
		files, err = provider.Resolve(req, rawCookies, apiUA)
		if err == nil {
			break
		}
		if opts.Ctrl.Interrupted() || ctx.Err() != nil {
			return FromInterrupt(opts.Ctrl, opts.Progress.Downloaded(), opts.Progress.Total())
		}
		ce := asCaptchaError(err)
		if ce == nil || opts.CaptchaHandler == nil || attempt >= maxCaptchaAttempts {
			return FailedCause(err)
		}
		if err := applyCaptchaAnswer(opts.CaptchaHandler, ce, &req); err != nil {
			return Failed(err.Error())
		}
	}
	if len(files) == 0 {
		return Failed("分享里没有可下载的文件")
	}
	if len(files) == 1 {
		return downloadSingleResolvedFile(provider, req.ShareURL, files[0], rawCookies, apiUA, opts)
	}

	rootName := strings.TrimSpace(opts.OutputName)
	if rootName == "" {
		rootName = provider.DisplayName()
	}
	task := BuildNetdiskBatchTask(provider, req, rootName, opts.SaveDir, opts.Connections, rawCookies, apiUA)
	task.CaptchaHandler = opts.CaptchaHandler
	outcome := DownloadNetdiskBatch(&task, apiUA, opts.Progress, opts.Ctrl, opts.Meta, opts.Limiter, opts.Proxy)
	if outcome.Kind == OutcomeCompleted && task.Netdisk != nil && task.Netdisk.ManifestPath != "" {
		RemoveNetdiskManifest(task.Netdisk.ManifestPath)
	}
	return outcome
}

func downloadSingleResolvedFile(
	provider ShareProvider,
	shareURL string,
	rf ResolvedFile,
	rawCookies, apiUA string,
	opts NetdiskDownloadOptions,
) JobOutcome {
	if err := os.MkdirAll(opts.SaveDir, 0o755); err != nil {
		return Failed(fmt.Sprintf("无法创建保存目录：%v", err))
	}
	name := strings.TrimSpace(opts.OutputName)
	if name == "" {
		name = strings.TrimSpace(rf.Filename)
	}
	if name == "" {
		name = FilenameFromURL(rf.Dlink)
	}
	name = SanitizeFilename(name)
	_, dest := UniquePath(opts.SaveDir, name)
	if rf.Size > 0 {
		opts.Progress.SetTotal(rf.Size)
	}

	dlOpts := ResolveDownloadOptions(provider, rf, rawCookies, shareURL, apiUA)
	defer func() {
		if rf.TransferPath != "" && rawCookies != "" {
			_ = CleanupProviderTransfers(context.Background(), provider.ID(), shareURL, rawCookies, []string{rf.TransferPath})
		}
	}()

	return DownloadHTTP(HTTPJob{
		URL:         rf.Dlink,
		Dest:        dest,
		Part:        dest + ".part",
		MetaPath:    dest + ".qg.json",
		Connections: SuggestedConnections(rf.Size, opts.Connections),
		UA:          dlOpts.UA,
		Referer:     dlOpts.Referer,
		Cookies:     dlOpts.Cookies,
		Progress:    opts.Progress,
		Ctrl:        opts.Ctrl,
		MaxPartSize: dlOpts.MaxPartSize,
		Limiter:     opts.Limiter,
		Proxy:       opts.Proxy,
	})
}
