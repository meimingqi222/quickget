// Command quickget-cli 是 QuickGet 的纯无头命令行入口（零 GUI / OpenGL 依赖）。
//
// 适合在无图形界面的 Linux 服务器、SSH 终端与容器环境中使用，与桌面端和 quickgetd
// 共享同一套下载内核、边扫边下调度以及全部内置（百度/夸克）与外部热插拔网盘插件。
package main

import (
	"os"

	"github.com/meimingqi222/quickget/internal/cli"
	_ "github.com/meimingqi222/quickget/internal/providers/all"
)

func main() {
	os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr, cli.RunConfig{
		ProgramName: "quickget-cli",
		HasGUI:      false,
	}))
}
