package core

import (
	"path/filepath"
)

// RunTask 按协议把任务交给 HTTP / FTP / HLS / BT，阻塞到下载结束。
func RunTask(task *Task, ua string, progress *LiveProgress, ctrl *Control, meta *LiveMeta, limiter *DownloadLimiter, proxy string) JobOutcome {
	logf("开始 %s %s -> %s", task.Protocol.Label(), task.URL, task.DestPath())
	switch task.Protocol {
	case ProtocolMagnet:
		return DownloadBT(BTJob{URL: task.URL, Dest: task.DestPath(), Progress: progress, Meta: meta, Ctrl: ctrl})
	case ProtocolNetdisk:
		return DownloadNetdiskBatch(task, ua, progress, ctrl, meta, limiter, proxy)
	case ProtocolFTP:
		return DownloadFTP(FTPJob{URL: task.URL, Dest: task.DestPath(), Part: task.PartPath(), Progress: progress, Ctrl: ctrl, Limiter: limiter})
	case ProtocolHLS:
		dest := task.DestPath()
		if filepath.Ext(dest) == ".m3u8" {
			dest = filepath.Join(filepath.Dir(dest), DefaultHLSFilename(task.URL))
		}
		return DownloadHLS(HLSJob{
			URL: task.URL, Dest: dest, Connections: task.Connections, UA: ua,
			Referer: task.Referer, Cookies: task.Cookies,
			Progress: progress, Ctrl: ctrl, Limiter: limiter, Proxy: proxy,
		})
	case ProtocolHTTP:
		// 若已注册网盘插件声明了该 CDN 直链的专用 UA / 分片上限且任务未显式指定，则自动套用。
		maxPart := task.MaxPartSize
		if ruleUA, rulePart, ok := MatchDirectURLRule(task.URL); ok {
			if task.UserAgent == "" && ruleUA != "" {
				ua = ruleUA
			}
			if maxPart == 0 && rulePart > 0 {
				maxPart = rulePart
			}
		}
		return DownloadHTTP(HTTPJob{
			URL: task.URL, Dest: task.DestPath(), Part: task.PartPath(), MetaPath: task.MetaPath(),
			Connections: task.Connections, UA: ua, Referer: task.Referer, Cookies: task.Cookies,
			Progress: progress, Ctrl: ctrl, MaxPartSize: maxPart, Limiter: limiter, Proxy: proxy,
			ExpectedSize: task.Size,
			FastFinalize: task.Size > 0 && task.Size <= smallFileFastThreshold,
		})
	}
	return Failed("无法识别的协议")
}
