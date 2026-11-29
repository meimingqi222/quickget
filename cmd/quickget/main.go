package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"slices"

	"github.com/meimingqi222/quickget/internal/app"
	"github.com/meimingqi222/quickget/internal/cli"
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
	return cli.Run(args, os.Stdout, os.Stderr, cli.RunConfig{
		ProgramName: "quickget",
		HasGUI:      true,
	})
}
