package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strconv"

	"github.com/meimingqi222/quickget/internal/app"
	"github.com/meimingqi222/quickget/internal/core"
	_ "github.com/meimingqi222/quickget/internal/providers/all"
)

func main() {
	defer func() {
		if rec := recover(); rec != nil {
			core.Logf("PANIC: %v\n%s", rec, debug.Stack())
			panic(rec)
		}
	}()
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if core.IsNativeHostInvocation(args) {
		core.RunNativeHost()
		return 0
	}
	if slices.Contains(args, "--install-host") {
		core.InstallNativeHost()
		fmt.Fprintln(os.Stderr, "已注册 Chromium Native Messaging 宿主。")
		return 0
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-V") {
		fmt.Println(core.Version)
		return 0
	}
	if len(args) > 0 && !slices.Contains(args, "--gui") {
		return cliMain(args)
	}

	if core.GUIAlive() {
		fmt.Fprintln(os.Stderr, "QuickGet 已在运行，请求前置已有窗口。")
		fmt.Fprintln(os.Stderr, "若确认没有任何窗口在跑，删除配置目录里的 gui.pid 后重试。")
		core.RequestRaise()
		return 0
	}
	guiLock := core.TryAcquireGUILock()
	if guiLock == nil {
		fmt.Fprintln(os.Stderr, "另一个 QuickGet 实例正持有单实例锁。")
		fmt.Fprintln(os.Stderr, "若确认没有窗口在跑，删除配置目录里的 gui.lock 后重试。")
		core.RequestRaise()
		return 0
	}
	defer guiLock.Close()
	core.WritePID()
	core.InitLog()
	core.LoadDefaultExternalProviders()

	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func cliMain(args []string) int {
	dir := core.DefaultDownloadDir()
	connections := uint32(16)
	var limitKiB uint64
	var proxy string
	var urls []string

	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dir", "-d":
			if i+1 < len(args) {
				dir = args[i+1]
				i++
				continue
			}
		case "--connections", "-c":
			if i+1 < len(args) {
				if n, err := strconv.ParseUint(args[i+1], 10, 32); err == nil {
					connections = uint32(n)
					i++
					continue
				}
			}
		case "--limit":
			if i+1 < len(args) {
				if n, err := strconv.ParseUint(args[i+1], 10, 64); err == nil {
					limitKiB = n
					i++
					continue
				}
			}
		case "--proxy":
			if i+1 < len(args) {
				proxy = args[i+1]
				i++
				continue
			}
		case "--help", "-h":
			fmt.Fprintln(os.Stderr, "QuickGet\n  quickget <url>...\n  --dir <path>   保存目录\n  --connections N  连接数（默认 16）\n  --limit KiB/s  全局限速（0 不限）\n  --proxy URL    HTTP/SOCKS5 代理\n  --gui          打开界面")
			return 0
		default:
			urls = append(urls, args[i])
		}
	}
	if len(urls) == 0 {
		fmt.Fprintln(os.Stderr, "请提供 URL。用法见 quickget --help。")
		return 2
	}

	ua := core.DefaultUA()
	limiter := core.NewDownloadLimiter(limitKiB * 1024)
	var failed int
	for _, u := range urls {
		proto := core.DetectProtocol(u)
		if proto == core.ProtocolUnknown {
			fmt.Fprintf(os.Stderr, "无法识别的协议：%s\n", u)
			failed++
			continue
		}
		var name string
		switch proto {
		case core.ProtocolHLS:
			name = core.DefaultHLSFilename(u)
		case core.ProtocolMagnet:
			name = core.FilenameFromSource(u)
		default:
			name = core.FilenameFromURL(u)
		}
		filename, dest := core.UniquePath(dir, name)
		fmt.Fprintf(os.Stderr, "→ %s\n", filename)
		outputDir := ""
		if proto == core.ProtocolMagnet {
			outputDir = dest
		}
		task := core.NewTask(proto, u, filename, dir, connections, 0, outputDir)
		task.StartedAt = nil
		progress := core.NewLiveProgress(0, 0)
		ctrl := core.NewControl()
		meta := core.NewLiveMeta()
		outcome := core.RunTask(&task, ua, progress, ctrl, meta, limiter, proxy)
		switch outcome.Kind {
		case core.OutcomeCompleted:
			fmt.Fprintf(os.Stderr, "  完成 %s (%s)\n", outcome.Path, core.FmtSize(outcome.Size))
		case core.OutcomeFailed:
			fmt.Fprintf(os.Stderr, "  失败：%s\n", outcome.Error)
			failed++
		default:
			fmt.Fprintf(os.Stderr, "  已中止：%v\n", outcome.Kind)
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}
