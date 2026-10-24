package ui

// 界面文案。中英各一份，渲染时按当前语言取。

import (
	"fmt"

	"github.com/meimingqi222/quickget/internal/core"
)

type Language = core.Language

const (
	LanguageZh = core.LanguageZh
	LanguageEn = core.LanguageEn
)

func pick(lang Language, zh, en string) string {
	if lang == LanguageEn {
		return en
	}
	return zh
}

func TrApp(lang Language) string          { return "QuickGet" }
func TrViewAll(lang Language) string      { return pick(lang, "全部", "All") }
func TrViewActive(lang Language) string   { return pick(lang, "进行中", "Active") }
func TrViewDone(lang Language) string     { return pick(lang, "已完成", "Done") }
func TrViewFailed(lang Language) string   { return pick(lang, "失败", "Failed") }
func TrViewSettings(lang Language) string { return pick(lang, "设置", "Settings") }
func TrURLPlaceholder(lang Language) string {
	return pick(lang, "粘贴链接或磁力链接，回车开始下载", "Paste a URL or magnet link, press Return")
}
func TrBtnAdd(lang Language) string       { return pick(lang, "下载", "Download") }
func TrBtnPaste(lang Language) string     { return pick(lang, "粘贴", "Paste") }
func TrBtnPause(lang Language) string     { return pick(lang, "暂停", "Pause") }
func TrBtnResume(lang Language) string    { return pick(lang, "继续", "Resume") }
func TrBtnRetry(lang Language) string     { return pick(lang, "重试", "Retry") }
func TrBtnRemove(lang Language) string    { return pick(lang, "删除", "Remove") }
func TrBtnOpen(lang Language) string      { return pick(lang, "打开", "Open") }
func TrBtnReveal(lang Language) string    { return pick(lang, "定位", "Reveal") }
func TrBtnPauseAll(lang Language) string  { return pick(lang, "全部暂停", "Pause all") }
func TrBtnResumeAll(lang Language) string { return pick(lang, "全部继续", "Resume all") }
func TrBtnClearDone(lang Language) string { return pick(lang, "清除已完成", "Clear completed") }
func TrBtnCancel(lang Language) string    { return pick(lang, "取消", "Cancel") }
func TrBtnBrowse(lang Language) string    { return pick(lang, "选择目录", "Browse") }
func TrBtnClear(lang Language) string     { return pick(lang, "清除", "Clear") }
func TrOn(lang Language) string           { return pick(lang, "开", "On") }
func TrOff(lang Language) string          { return pick(lang, "关", "Off") }

func TrConfirmDeleteTitle(lang Language) string {
	return pick(lang, "删除这个任务？", "Delete this task?")
}
func TrConfirmDeleteBody(lang Language, name string) string {
	if lang == LanguageEn {
		return fmt.Sprintf("“%s” will be removed from the list, and its files moved to Trash.", name)
	}
	return fmt.Sprintf("「%s」会从列表里去掉，相关文件会移到废纸篓。", name)
}
func TrConfirmDeleteAction(lang Language) string {
	return pick(lang, "删除", "Delete")
}
func TrConfirmClearTitle(lang Language) string {
	return pick(lang, "清除已完成的任务？", "Clear completed tasks?")
}
func TrConfirmClearBody(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Remove %d completed items from the list. Files stay in the download folder.", n)
	}
	return fmt.Sprintf("从列表移除 %d 项，文件仍留在下载目录。", n)
}
func TrConfirmClearAction(lang Language) string {
	return pick(lang, "清除", "Clear")
}
func TrConfirmAddTitle(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Add %d downloads?", n)
	}
	return fmt.Sprintf("添加 %d 个下载任务？", n)
}
func TrConfirmAddBody(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%d items arrived together. They will start only after you confirm.", n)
	}
	return fmt.Sprintf("短时间内收到 %d 项。确认后才会开始下载。", n)
}
func TrConfirmAddAction(lang Language) string {
	return pick(lang, "添加", "Add")
}
func TrConfirmAddMore(lang Language, n int) string {
	if lang == LanguageEn {
		if n == 1 {
			return "and 1 more"
		}
		return fmt.Sprintf("and %d more", n)
	}
	return fmt.Sprintf("还有 %d 个", n)
}

func TrDetailURL(lang Language) string          { return pick(lang, "链接", "URL") }
func TrDetailSave(lang Language) string         { return pick(lang, "保存到", "Save to") }
func TrDetailStarted(lang Language) string      { return pick(lang, "开始时间", "Started") }
func TrDetailFinished(lang Language) string     { return pick(lang, "完成时间", "Finished") }
func TrDetailDuration(lang Language) string     { return pick(lang, "耗时", "Duration") }
func TrDetailAverageSpeed(lang Language) string { return pick(lang, "平均速度", "Average speed") }
func TrDetailWaiting(lang Language) string {
	return pick(lang, "正在获取文件列表…", "Waiting for torrent metadata…")
}
func TrDetailPeersLabel(lang Language) string { return pick(lang, "节点", "Peers") }

func TrDetailFiles(lang Language, n int) string {
	if lang == LanguageEn {
		if n == 1 {
			return "1 file"
		}
		return fmt.Sprintf("%d files", n)
	}
	return fmt.Sprintf("%d 个文件", n)
}

func TrDetailPeers(lang Language, p core.BtPeers) string {
	if p.IsIdle() {
		return pick(lang, "还没有节点", "no peers yet")
	}
	if lang == LanguageEn {
		switch {
		case p.Live == 0:
			return fmt.Sprintf("connecting %d · seen %d", p.Connecting, p.Seen)
		case p.LiveTCP > 0 && p.LiveUTP > 0:
			return fmt.Sprintf("%d live (TCP %d / uTP %d) · %d seen", p.Live, p.LiveTCP, p.LiveUTP, p.Seen)
		case p.LiveUTP > 0:
			return fmt.Sprintf("%d live (uTP %d) · %d seen", p.Live, p.LiveUTP, p.Seen)
		default:
			return fmt.Sprintf("%d live · %d seen", p.Live, p.Seen)
		}
	}
	switch {
	case p.Live == 0:
		return fmt.Sprintf("正在连接 %d · 已知 %d", p.Connecting, p.Seen)
	case p.LiveTCP > 0 && p.LiveUTP > 0:
		return fmt.Sprintf("连接 %d（TCP %d / uTP %d）· 已知 %d", p.Live, p.LiveTCP, p.LiveUTP, p.Seen)
	case p.LiveUTP > 0:
		return fmt.Sprintf("连接 %d（uTP %d）· 已知 %d", p.Live, p.LiveUTP, p.Seen)
	default:
		return fmt.Sprintf("连接 %d · 已知 %d", p.Live, p.Seen)
	}
}

func TrEmptyAll(lang Language) string {
	return pick(lang, "暂无任务。粘贴链接开始下载。", "No tasks. Paste a URL to start.")
}
func TrEmptyActive(lang Language) string {
	return pick(lang, "没有正在进行的下载。", "No active downloads.")
}
func TrEmptyDone(lang Language) string {
	return pick(lang, "还没有已完成的任务。", "No completed downloads.")
}
func TrEmptyFailed(lang Language) string {
	return pick(lang, "没有失败的任务。", "No failed downloads.")
}

func TrStatusReady(lang Language) string   { return pick(lang, "就绪", "Ready") }
func TrStatusTrashed(lang Language) string { return pick(lang, "已移到废纸篓", "Moved to Trash") }
func TrStatusBadURL(lang Language) string {
	return pick(lang, "无法识别的链接。", "Unrecognized URL.")
}

func TrStatusAdded(lang Language, name string) string {
	return pick(lang, "已加入队列："+name, "Queued: "+name)
}
func TrStatusAlready(lang Language, name string) string {
	return pick(lang, "已在下载："+name, "Already downloading: "+name)
}
func TrStatusAlreadyDone(lang Language, name string) string {
	return pick(lang, "已下载过："+name, "Already downloaded: "+name)
}
func TrStatusDone(lang Language, name string) string {
	return pick(lang, "下载完成："+name, "Completed: "+name)
}
func TrStatusFail(lang Language, msg string) string {
	return pick(lang, "下载失败："+msg, "Failed: "+msg)
}
func TrNetdiskResolving(lang Language, name string) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Resolving %s direct links…", name)
	}
	return fmt.Sprintf("正在解析%s直链…", name)
}
func TrNetdiskAdded(lang Language, name string, count int, account core.AccountInfo) string {
	var who string
	if account.LoggedIn {
		switch account.Speed {
		case core.SpeedFull:
			lbl := account.Label
			if lbl == "" {
				lbl = pick(lang, "会员", "member")
			}
			if lang == LanguageEn {
				who = lbl + " full speed"
			} else {
				who = lbl + "满速"
			}
		case core.SpeedBoosted:
			lbl := account.Label
			if lbl == "" {
				lbl = pick(lang, "会员", "member")
			}
			who = lbl
		}
	}
	tail := fmt.Sprintf("已加入 %d 个文件", count)
	if lang == LanguageEn {
		tail = fmt.Sprintf("queued %d file(s)", count)
	}
	if who != "" {
		if lang == LanguageEn {
			return fmt.Sprintf("%s: accelerated as %s, %s", name, who, tail)
		}
		return fmt.Sprintf("%s：以%s身份加速，%s", name, who, tail)
	}
	if !account.LoggedIn && account.Speed == core.SpeedThrottled {
		if lang == LanguageEn {
			return fmt.Sprintf("%s: guest (throttled). Log in via the browser to speed up; %s", name, tail)
		}
		return fmt.Sprintf("%s：游客身份（限速）。在浏览器登录后可提速，%s", name, tail)
	}
	if lang == LanguageEn {
		return fmt.Sprintf("%s: %s", name, tail)
	}
	return fmt.Sprintf("%s：%s", name, tail)
}

func TrNetdiskUnsupported(lang Language, name string) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Unsupported netdisk link (%s).", name)
	}
	return fmt.Sprintf("暂不支持该网盘链接（%s）。", name)
}
func TrNetdiskFail(lang Language, name, msg string) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%s resolve failed: %s", name, msg)
	}
	return fmt.Sprintf("%s解析失败：%s", name, msg)
}
func TrNetdiskAlready(lang Language, provider string, count int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%s: %d file(s) already in the task list", provider, count)
	}
	return fmt.Sprintf("%s：%d 个文件已在任务列表中", provider, count)
}
func TrStatusPaused(lang Language, name string) string {
	return pick(lang, "已暂停："+name, "Paused: "+name)
}
func TrStatusPausedAll(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Paused %d items", n)
	}
	return fmt.Sprintf("已暂停 %d 项", n)
}
func TrStatusResumedAll(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Resumed %d items", n)
	}
	return fmt.Sprintf("已继续 %d 项", n)
}
func TrStatusHeldCaptures(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Added %d items, paused", n)
	}
	return fmt.Sprintf("已加入 %d 项，先暂停", n)
}
func TrStatusSpeed(lang Language, speed string, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%d downloading · %s", n, speed)
	}
	return fmt.Sprintf("下载中 %d 项 · %s", n, speed)
}
func TrClipboardHint(lang Language) string {
	return pick(lang, "剪贴板中有链接，是否下载？", "Clipboard has a URL. Download it?")
}
func TrClipboardHintN(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Clipboard has %d URLs. Download them?", n)
	}
	return fmt.Sprintf("剪贴板中有 %d 条链接，是否下载？", n)
}

func TrStatusLabel(lang Language, s core.TaskStatus) string {
	switch s {
	case core.StatusQueued:
		return pick(lang, "排队中", "Queued")
	case core.StatusProbing:
		return pick(lang, "探测中", "Probing")
	case core.StatusDownloading:
		return pick(lang, "下载中", "Downloading")
	case core.StatusPaused:
		return pick(lang, "已暂停", "Paused")
	case core.StatusCompleted:
		return pick(lang, "已完成", "Done")
	case core.StatusFailed:
		return pick(lang, "失败", "Failed")
	case core.StatusCancelled:
		return pick(lang, "取消", "Cancelled")
	default:
		return pick(lang, "未知", "Unknown")
	}
}

func TrSettingsSecDownload(lang Language) string {
	return pick(lang, "下载与存储", "Download & Storage")
}
func TrSettingsSecNetwork(lang Language) string {
	return pick(lang, "网络与传输", "Network & Transfer")
}
func TrSettingsSecGeneral(lang Language) string {
	return pick(lang, "常规与偏好", "General & Preferences")
}
func TrSettingsSecAbout(lang Language) string {
	return pick(lang, "关于与扩展", "About & Extensions")
}
func TrSettingsLimitSub(lang Language) string {
	return pick(lang, "单位 KiB/s，设为 0 表示不限制", "In KiB/s, set to 0 for unlimited")
}
func TrSettingsClipSub(lang Language) string {
	return pick(lang, "复制下载链接时自动弹出新建任务", "Automatically prompt when download link is copied")
}
func TrSettingsFolder(lang Language) string {
	return pick(lang, "默认保存目录", "Default save folder")
}
func TrSettingsConn(lang Language) string {
	return pick(lang, "单文件连接分段数", "Connections per file")
}
func TrSettingsConc(lang Language) string {
	return pick(lang, "同时下载任务数", "Concurrent downloads")
}
func TrSettingsLimit(lang Language) string {
	return pick(lang, "全局下载限速", "Global download limit")
}
func TrSettingsProxy(lang Language) string { return pick(lang, "网络代理", "Network proxy") }
func TrSettingsUA(lang Language) string    { return "User-Agent" }
func TrSettingsClip(lang Language) string  { return pick(lang, "监听剪贴板", "Watch clipboard") }
func TrSettingsLang(lang Language) string  { return pick(lang, "界面语言", "Language") }
func TrSettingsBlurb(lang Language) string {
	return pick(lang, "支持 HTTP / HTTPS / FTP / HLS / BT。多连接分段下载，支持断点续传。", "HTTP, HTTPS, FTP, HLS, BitTorrent. Multi-connection segmented download with resume.")
}
func TrSettingsExt(lang Language) string {
	return pick(lang, "Chromium 扩展：右键链接投递到 QuickGet，并带上登录 Cookie。默认不接管浏览器下载。", "Chromium extension: right-click a link to send it here with cookies. Browser downloads are not hijacked by default.")
}

func TrUpdateCheck(lang Language) string { return pick(lang, "检查更新", "Check for Updates") }
func TrUpdateChecking(lang Language) string {
	return pick(lang, "正在检查更新…", "Checking for updates…")
}
func TrUpdateAvailable(lang Language) string {
	return pick(lang, "发现新版本", "Update Available")
}
func TrUpdateLatest(lang Language) string { return pick(lang, "已是最新版本", "Up to date") }
func TrUpdateDownload(lang Language) string {
	return pick(lang, "下载并安装", "Download & Install")
}
func TrUpdateDownloading(lang Language) string {
	return pick(lang, "正在下载更新…", "Downloading update…")
}
func TrUpdateVerifying(lang Language) string {
	return pick(lang, "正在校验完整性…", "Verifying checksum…")
}
func TrUpdateRestartInstall(lang Language) string {
	return pick(lang, "重启并安装", "Restart & Install")
}
func TrUpdateInstalling(lang Language) string {
	return pick(lang, "正在准备安装…", "Preparing update…")
}
func TrUpdateFailed(lang Language) string { return pick(lang, "更新失败", "Update Failed") }
func TrUpdateRetry(lang Language) string  { return pick(lang, "重试", "Retry") }
func TrUpdateLater(lang Language) string  { return pick(lang, "稍后再说", "Later") }
func TrUpdateSkip(lang Language) string   { return pick(lang, "跳过此版本", "Skip this version") }
func TrUpdateReadyHint(lang Language) string {
	return pick(lang, "新版本已下载完毕。点击重启将自动替换并启动新版本。", "Update downloaded. Restart to replace and launch the new version.")
}
func TrUpdateAutoCheck(lang Language) string {
	return pick(lang, "自动检查更新", "Check for updates automatically")
}
func TrUpdateAutoCheckSub(lang Language) string {
	return pick(lang, "启动时及每隔 4 小时在后台静默检查新版本", "Check in background on startup and every 4 hours")
}
func TrUpdateActiveTasksWarn(lang Language, count int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%d downloads are active. Progress will be saved before restart. Update now?", count)
	}
	return fmt.Sprintf("当前有 %d 个下载任务正在进行。重启将保存进度并无缝接续，是否立即更新？", count)
}
func TrUpdateDialogTitle(lang Language) string { return pick(lang, "软件更新", "Software Update") }

func TrBtnSelectAll(lang Language) string   { return pick(lang, "全选", "Select All") }
func TrBtnUnselectAll(lang Language) string { return pick(lang, "取消选择", "Deselect All") }
func TrSelectedCount(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%d selected", n)
	}
	return fmt.Sprintf("已选 %d 项", n)
}
func TrBtnPauseSelected(lang Language) string  { return pick(lang, "暂停", "Pause") }
func TrBtnResumeSelected(lang Language) string { return pick(lang, "继续", "Resume") }
func TrBtnRemoveSelected(lang Language) string { return pick(lang, "删除", "Delete") }
func TrBtnCopyLink(lang Language) string       { return pick(lang, "复制链接", "Copy link") }
func TrBtnCopyLinks(lang Language) string      { return pick(lang, "复制链接", "Copy links") }
func TrBtnCopyPath(lang Language) string       { return pick(lang, "复制路径", "Copy path") }
func TrBtnCopyError(lang Language) string      { return pick(lang, "复制错误", "Copy error") }
func TrCopiedToClipboard(lang Language) string {
	return pick(lang, "已复制到剪贴板", "Copied to clipboard")
}
func TrInspectorTitle(lang Language) string { return pick(lang, "任务详情", "Task Details") }
func TrDetailSpeed(lang Language) string    { return pick(lang, "下载速度", "Download speed") }
func TrDetailThreads(lang Language) string  { return pick(lang, "并发连接", "Connections") }
func TrDetailThreadsVal(lang Language, n uint32) string {
	if lang == LanguageEn {
		return fmt.Sprintf("%d threads", n)
	}
	return fmt.Sprintf("%d 线程", n)
}
func TrDetailCreated(lang Language) string   { return pick(lang, "添加时间", "Added") }
func TrDetailSize(lang Language) string      { return pick(lang, "文件大小", "Size") }
func TrDetailProtocol(lang Language) string  { return pick(lang, "下载协议", "Protocol") }
func TrDetailStatus(lang Language) string    { return pick(lang, "当前状态", "Status") }
func TrDetailError(lang Language) string     { return pick(lang, "错误原因", "Error") }
func TrDetailUserAgent(lang Language) string { return "User-Agent" }
func TrDetailReferer(lang Language) string   { return pick(lang, "引用来源", "Referer") }

func TrConfirmRemoveSelectedTitle(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Delete %d selected tasks?", n)
	}
	return fmt.Sprintf("删除选中的 %d 个任务？", n)
}
func TrConfirmRemoveSelectedBody(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Remove %d tasks from the list and move their files to Trash.", n)
	}
	return fmt.Sprintf("选中的 %d 个任务将从列表中移除，对应文件将移入废纸篓。", n)
}
func TrStatusPausedN(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Paused %d tasks", n)
	}
	return fmt.Sprintf("已暂停 %d 项任务", n)
}
func TrStatusResumedN(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Resumed %d tasks", n)
	}
	return fmt.Sprintf("已继续 %d 项任务", n)
}
func TrStatusRemovedN(lang Language, n int) string {
	if lang == LanguageEn {
		return fmt.Sprintf("Removed %d tasks", n)
	}
	return fmt.Sprintf("已删除 %d 项任务", n)
}
