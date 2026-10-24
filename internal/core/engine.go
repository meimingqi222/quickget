package core

import (
	"path/filepath"
	"strings"
)

// BaiduPCSUA 是百度 PCS 直链下载用 UA：CDN 只认安卓客户端，浏览器 / 桌面 UA 都会被拒。
const BaiduPCSUA = "netdisk;P2SP;3.0.0.8;netdisk;11.12.3;ANG-AN00;android-android;10.0;JSbridge4.4.0;jointBridge;1.1.0;"

// BaiduPCSPartSize：百度 PCS 直链单次 Range > 4MB 触发 31326 风控降速。
const BaiduPCSPartSize = 4 * 1024 * 1024

func IsBaiduPCSURL(u string) bool {
	return strings.Contains(u, "baidupcs.com") || strings.Contains(u, "pcs.baidu.com") || strings.Contains(u, "baidupcs")
}

// RunTask 按协议把任务交给 HTTP / FTP / HLS / BT，阻塞到下载结束。
func RunTask(task *Task, ua string, progress *LiveProgress, ctrl *Control, meta *LiveMeta, limiter *DownloadLimiter, proxy string) JobOutcome {
	logf("开始 %s %s -> %s", task.Protocol.Label(), task.URL, task.DestPath())
	switch task.Protocol {
	case ProtocolMagnet:
		return DownloadBT(BTJob{URL: task.URL, Dest: task.DestPath(), Progress: progress, Meta: meta, Ctrl: ctrl})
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
		// 任何入口（GUI 普通 URL / 网盘解析 / daemon）若未显式指定，百度 PCS 直链统一
		// 套用安卓 UA + 4MB 分片，避免因桌面 UA / 大分片被降速。
		maxPart := task.MaxPartSize
		if IsBaiduPCSURL(task.URL) {
			if task.UserAgent == "" {
				ua = BaiduPCSUA
			}
			if maxPart == 0 {
				maxPart = BaiduPCSPartSize
			}
		}
		return DownloadHTTP(HTTPJob{
			URL: task.URL, Dest: task.DestPath(), Part: task.PartPath(), MetaPath: task.MetaPath(),
			Connections: task.Connections, UA: ua, Referer: task.Referer, Cookies: task.Cookies,
			Progress: progress, Ctrl: ctrl, MaxPartSize: maxPart, Limiter: limiter, Proxy: proxy,
		})
	}
	return Failed("无法识别的协议")
}
