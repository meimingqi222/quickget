// Command quickgetd 是 QuickGet 的本机下载守护进程。
//
// 该进程只接受 loopback 请求，供 baidu-share 等上层服务调用；绝不直接暴露到局域网。
// 下载任务 API 会在此稳定边界上逐步扩展，避免 Web 服务通过 CLI/stdout 驱动下载内核。
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"github.com/meimingqi222/quickget/internal/core"
	_ "github.com/meimingqi222/quickget/internal/providers/all"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	token := os.Getenv("QUICKGETD_TOKEN")
	if token == "" {
		return fmt.Errorf("必须设置 QUICKGETD_TOKEN，拒绝启动未认证的下载守护进程")
	}
	if len(token) < 32 {
		return fmt.Errorf("QUICKGETD_TOKEN 至少需要 32 个字符")
	}

	listen := os.Getenv("QUICKGETD_LISTEN")
	if listen == "" {
		listen = "127.0.0.1:18667"
	}
	if err := checkLoopback(listen); err != nil {
		return err
	}

	root := os.Getenv("QUICKGETD_DOWNLOAD_DIR")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		root = filepath.Join(home, "Downloads")
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("无法创建 QUICKGETD_DOWNLOAD_DIR：%v", err)
	}
	root, err := canonicalize(root)
	if err != nil {
		return fmt.Errorf("无法解析 QUICKGETD_DOWNLOAD_DIR：%v", err)
	}

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("无法绑定 quickgetd 监听地址：%v", err)
	}
	if n := core.LoadDefaultExternalProviders(); n > 0 {
		fmt.Fprintf(os.Stderr, "quickgetd 已加载 %d 个外部网盘插件\n", n)
	}
	fmt.Fprintf(os.Stderr, "quickgetd 正在监听 http://%s\n", listen)
	return http.Serve(ln, newServer(token, root).routes())
}

// checkLoopback 要求监听地址是 IP:端口 且 IP 为回环地址，不接受主机名。
func checkLoopback(listen string) error {
	host, _, err := net.SplitHostPort(listen)
	ip := net.ParseIP(host)
	if err != nil || ip == nil {
		return fmt.Errorf("QUICKGETD_LISTEN 必须是 IP:端口，例如 127.0.0.1:18667")
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("quickgetd 只能绑定 loopback 地址，不能暴露到局域网")
	}
	return nil
}
