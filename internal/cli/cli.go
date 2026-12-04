// Package cli 实现 QuickGet 的共享命令行入口（零 GUI 依赖）。
//
// 同时供 `cmd/quickget`（桌面+CLI 一体化二进制）与 `cmd/quickget-cli`（纯无头精简二进制）复用，
// 共享同一套 internal/core 下载引擎、边扫边下调度与全部内置/外部网盘插件。
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
)

// Options 是解析后的命令行参数。
type Options struct {
	Dir           string
	Output        string
	Connections   uint32
	LimitKiB      uint64
	Proxy         string
	UA            string
	Referer       string
	Provider      string
	Cookie        string
	CookieFile    string
	Pwd           string
	RemoteDir     string
	ListOnly      bool
	ShowProviders bool
	Quiet         bool
	ShowHelp      bool
	ShowVersion   bool
	URLs          []string
}

// RunConfig 允许调用方定制帮助文案中的程序名与是否展示 --gui 提示。
type RunConfig struct {
	ProgramName     string
	HasGUI          bool
	NoSignals       bool // 单元测试可置 true 跳过全局信号注册
	CaptchaInput    io.Reader
	CaptchaImageDir string
}

// Run 执行 CLI 主流程并返回进程退出码。
func Run(args []string, stdout, stderr io.Writer, cfg RunConfig) int {
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	if cfg.ProgramName == "" {
		cfg.ProgramName = "quickget"
	}

	opts, err := ParseArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "参数错误：%v\n用法见 %s --help\n", err, cfg.ProgramName)
		return 2
	}
	if opts.ShowHelp {
		printHelp(stderr, cfg)
		return 0
	}
	if opts.ShowVersion {
		fmt.Fprintln(stdout, core.Version)
		return 0
	}

	// CLI 模式自动加载外部热插拔网盘插件（目录不存在时静默跳过）。
	core.LoadDefaultExternalProviders()

	if opts.ShowProviders {
		printProviders(stdout)
		return 0
	}
	if len(opts.URLs) == 0 {
		fmt.Fprintf(stderr, "请提供至少一个 URL。用法见 %s --help\n", cfg.ProgramName)
		return 2
	}
	if opts.Output != "" && len(opts.URLs) > 1 {
		fmt.Fprintln(stderr, "参数错误：--output / -o 仅支持单个 URL")
		return 2
	}

	cookies, err := loadCookies(opts)
	if err != nil {
		fmt.Fprintf(stderr, "读取 Cookie 失败：%v\n", err)
		return 2
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		activeMu    sync.Mutex
		activeCtrl  *core.Control
		interrupted bool
	)
	setActiveCtrl := func(c *core.Control) {
		activeMu.Lock()
		activeCtrl = c
		if interrupted && c != nil {
			c.Stop()
		}
		activeMu.Unlock()
	}

	if !cfg.NoSignals {
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(sigCh)
		go func() {
			first := true
			for range sigCh {
				if first {
					first = false
					activeMu.Lock()
					interrupted = true
					c := activeCtrl
					activeMu.Unlock()
					cancel()
					if c != nil {
						c.Stop()
					}
					if !opts.Quiet {
						fmt.Fprint(stderr, "\r\033[K正在中止并保存进度/清理临时文件（再按一次 Ctrl+C 强制退出）…\n")
					}
				} else {
					os.Exit(130)
				}
			}
		}()
	}

	ua := opts.UA
	if ua == "" {
		ua = core.DefaultUA()
	}
	limiter := core.NewDownloadLimiter(opts.LimitKiB * 1024)
	captchaInput := cfg.CaptchaInput
	if captchaInput == nil {
		captchaInput = os.Stdin
	}
	prompter := captchaPrompter{in: captchaInput, out: stderr, imageDir: cfg.CaptchaImageDir}

	var failed int
	for _, u := range opts.URLs {
		if ctx.Err() != nil {
			break
		}
		provider, isNetdisk := matchNetdiskProvider(opts.Provider, u)
		if opts.Provider != "" && !isNetdisk {
			fmt.Fprintf(stderr, "未找到指定的网盘插件：%s（可用 %s --providers 查看已加载插件）\n", opts.Provider, cfg.ProgramName)
			return 2
		}

		if opts.ListOnly {
			if !isNetdisk {
				fmt.Fprintf(stderr, "--list 仅支持已注册网盘插件的分享链接：%s\n", u)
				failed++
				continue
			}
			if err := runListNetdisk(ctx, provider, u, opts, cookies, ua, stdout, stderr, prompter); err != nil {
				fmt.Fprintf(stderr, "扫描失败：%v\n", err)
				failed++
			}
			continue
		}

		if isNetdisk {
			if ok := runDownloadNetdisk(ctx, provider, u, opts, cookies, ua, limiter, stderr, setActiveCtrl, prompter); !ok {
				failed++
			}
			continue
		}

		if ok := runDownloadDirect(ctx, u, opts, cookies, ua, limiter, stderr, setActiveCtrl); !ok {
			failed++
		}
	}

	activeMu.Lock()
	wasInterrupted := interrupted
	activeMu.Unlock()
	if wasInterrupted {
		return 130
	}
	if failed > 0 {
		return 1
	}
	return 0
}

// ParseArgs 解析命令行参数，同时支持 `--flag val`、`--flag=val` 与短参数。
func ParseArgs(args []string) (Options, error) {
	opts := Options{
		Dir:         core.DefaultDownloadDir(),
		Connections: 16,
	}
	afterDoubleDash := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if afterDoubleDash {
			opts.URLs = append(opts.URLs, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			opts.URLs = append(opts.URLs, arg)
			continue
		}

		name, inlineVal, hasInline := strings.Cut(arg, "=")
		nextVal := func() (string, error) {
			if hasInline {
				return inlineVal, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("参数 %s 缺少值", name)
			}
			i++
			return args[i], nil
		}

		switch name {
		case "-h", "--help":
			opts.ShowHelp = true
			return opts, nil
		case "-V", "--version":
			opts.ShowVersion = true
			return opts, nil
		case "--providers":
			opts.ShowProviders = true
		case "--list":
			opts.ListOnly = true
		case "-q", "--quiet":
			opts.Quiet = true
		case "-d", "--dir":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Dir = v
		case "-o", "--output":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Output = v
		case "-c", "--connections":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil || n == 0 || n > 64 {
				return opts, fmt.Errorf("--connections 须为 1~64 的整数，收到 %q", v)
			}
			opts.Connections = uint32(n)
		case "--limit":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return opts, fmt.Errorf("--limit 须为非负整数（KiB/s），收到 %q", v)
			}
			opts.LimitKiB = n
		case "--proxy":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Proxy = v
		case "--ua":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.UA = v
		case "--referer":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Referer = v
		case "--provider":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Provider = strings.TrimSpace(v)
		case "--cookie":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Cookie = v
		case "--cookie-file":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.CookieFile = v
		case "--pwd", "--sekey":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.Pwd = strings.TrimSpace(v)
		case "--remote-dir":
			v, err := nextVal()
			if err != nil {
				return opts, err
			}
			opts.RemoteDir = strings.TrimSpace(v)
		default:
			return opts, fmt.Errorf("未知参数：%s", arg)
		}
	}
	return opts, nil
}

func loadCookies(opts Options) (string, error) {
	if strings.TrimSpace(opts.Cookie) != "" {
		return strings.TrimSpace(opts.Cookie), nil
	}
	if strings.TrimSpace(opts.CookieFile) != "" {
		raw, err := os.ReadFile(opts.CookieFile)
		if err != nil {
			return "", err
		}
		// 允许多行文本，合并为单行 HTTP Cookie 头。
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		var kept []string
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			kept = append(kept, line)
		}
		return strings.Join(kept, "; "), nil
	}
	if env := strings.TrimSpace(os.Getenv("QUICKGET_COOKIE")); env != "" {
		return env, nil
	}
	return "", nil
}

func matchNetdiskProvider(explicitID, rawURL string) (core.ShareProvider, bool) {
	if explicitID != "" {
		return core.FindProvider(explicitID, rawURL)
	}
	return core.FindProvider("", rawURL)
}

func buildNetdiskReq(providerID, shareURL string, opts Options) core.NetdiskRequest {
	req := core.NetdiskRequest{
		Provider: providerID,
		ShareURL: shareURL,
		Dir:      opts.RemoteDir,
	}
	if opts.Pwd != "" {
		p := opts.Pwd
		req.Sekey = &p
	}
	return req
}

func runListNetdisk(
	ctx context.Context,
	provider core.ShareProvider,
	shareURL string,
	opts Options,
	cookies, ua string,
	stdout, stderr io.Writer,
	prompter captchaPrompter,
) error {
	if !opts.Quiet {
		fmt.Fprintf(stderr, "→ [%s] 正在扫描目录…\n", provider.DisplayName())
	}
	req := buildNetdiskReq(provider.ID(), shareURL, opts)
	var lastPrint time.Time
	var res *core.ShareEnumResult
	var err error
	for attempt := 0; ; attempt++ {
		res, err = core.ListNetdiskShare(ctx, provider, req, cookies, ua, func(p core.EnumProgress) {
			if opts.Quiet || time.Since(lastPrint) < 300*time.Millisecond {
				return
			}
			lastPrint = time.Now()
			fmt.Fprintf(stderr, "\r\033[K  已扫 %d 个目录，发现 %d 个文件（%s）…", p.DirsScanned, p.FilesFound, core.FmtSize(p.TotalBytes))
		})
		if err == nil {
			break
		}
		var ce *core.CaptchaError
		if !errors.As(err, &ce) || attempt >= 5 {
			return err
		}
		answer, promptErr := prompter.prompt(ce, shareURL, cookies, ua)
		if promptErr != nil {
			return promptErr
		}
		req.Vcode = answer
		req.VcodeStr = ce.VcodeStr
		req.CaptchaKind = ce.Kind
	}
	if !opts.Quiet && !lastPrint.IsZero() {
		fmt.Fprint(stderr, "\r\033[K")
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "# %s [%s] — 共 %d 个文件（%s）\n", res.RootName, provider.DisplayName(), len(res.Files), core.FmtSize(res.TotalSize))
	for _, f := range res.Files {
		rel := f.RelPath
		if rel == "" {
			rel = f.Name
		}
		fmt.Fprintf(stdout, "%10s  %s\n", core.FmtSize(f.Size), rel)
	}
	return nil
}

func runDownloadNetdisk(
	ctx context.Context,
	provider core.ShareProvider,
	shareURL string,
	opts Options,
	cookies, ua string,
	limiter *core.DownloadLimiter,
	stderr io.Writer,
	setActiveCtrl func(*core.Control),
	prompter captchaPrompter,
) bool {
	req := buildNetdiskReq(provider.ID(), shareURL, opts)
	progress := core.NewLiveProgress(0, 0)
	ctrl := core.NewControl()
	meta := core.NewLiveMeta()
	setActiveCtrl(ctrl)
	defer setActiveCtrl(nil)

	stopProg := startProgressPrinter(stderr, progress, meta, opts.Quiet)
	outcome := core.DownloadNetdiskShare(ctx, provider, req, core.NetdiskDownloadOptions{
		SaveDir:     opts.Dir,
		OutputName:  opts.Output,
		Connections: opts.Connections,
		Cookies:     cookies,
		UA:          ua,
		Proxy:       opts.Proxy,
		Limiter:     limiter,
		Progress:    progress,
		Ctrl:        ctrl,
		Meta:        meta,
		OnStatus: func(msg string) {
			if !opts.Quiet {
				fmt.Fprintf(stderr, "\r\033[K→ %s\n", msg)
			}
		},
		CaptchaHandler: func(ce *core.CaptchaError) (string, error) {
			return prompter.prompt(ce, shareURL, cookies, ua)
		},
	})
	stopProg()
	return printOutcome(stderr, outcome, opts.Quiet)
}

func runDownloadDirect(
	ctx context.Context,
	rawURL string,
	opts Options,
	cookies, ua string,
	limiter *core.DownloadLimiter,
	stderr io.Writer,
	setActiveCtrl func(*core.Control),
) bool {
	proto := core.DetectProtocol(rawURL)
	if proto == core.ProtocolUnknown {
		fmt.Fprintf(stderr, "无法识别的协议：%s\n", rawURL)
		return false
	}
	name := strings.TrimSpace(opts.Output)
	if name == "" {
		switch proto {
		case core.ProtocolHLS:
			name = core.DefaultHLSFilename(rawURL)
		case core.ProtocolMagnet:
			name = core.FilenameFromSource(rawURL)
		default:
			name = core.FilenameFromURL(rawURL)
		}
	} else {
		name = core.SanitizeFilename(name)
	}
	if err := os.MkdirAll(opts.Dir, 0o755); err != nil {
		fmt.Fprintf(stderr, "无法创建保存目录：%v\n", err)
		return false
	}
	filename, dest := core.UniquePath(opts.Dir, name)
	if !opts.Quiet {
		fmt.Fprintf(stderr, "→ %s\n", filename)
	}
	outputDir := ""
	if proto == core.ProtocolMagnet {
		outputDir = dest
	}
	task := core.NewTask(proto, rawURL, filename, opts.Dir, opts.Connections, 0, outputDir)
	task.StartedAt = nil
	if opts.UA != "" {
		task.UserAgent = opts.UA
	}
	if opts.Referer != "" {
		task.Referer = opts.Referer
	}
	if cookies != "" {
		task.Cookies = cookies
	}
	progress := core.NewLiveProgress(0, 0)
	ctrl := core.NewControl()
	meta := core.NewLiveMeta()
	setActiveCtrl(ctrl)
	defer setActiveCtrl(nil)

	if ctx.Err() != nil {
		ctrl.Stop()
	}

	stopProg := startProgressPrinter(stderr, progress, meta, opts.Quiet)
	outcome := core.RunTask(&task, ua, progress, ctrl, meta, limiter, opts.Proxy)
	stopProg()
	return printOutcome(stderr, outcome, opts.Quiet)
}

func startProgressPrinter(w io.Writer, progress *core.LiveProgress, meta *core.LiveMeta, quiet bool) func() {
	if quiet {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		ticks := 0
		printed := false
		for {
			select {
			case <-done:
				if printed {
					fmt.Fprint(w, "\r\033[K")
				}
				return
			case <-ticker.C:
				ticks++
				if ticks%3 == 0 {
					progress.TickSpeed(900)
				}
				dl := progress.Downloaded()
				total := progress.Total()
				speed := progress.Speed()
				snap := meta.Snapshot()
				totalFiles, compFiles, scanning := snap.TotalFiles, snap.CompletedFiles, snap.Scanning
				if dl == 0 && total == 0 && totalFiles == 0 && !scanning {
					continue
				}
				printed = true
				var pctStr string
				if total > 0 {
					pct := min(100.0, float64(dl)*100.0/float64(total))
					pctStr = fmt.Sprintf("%5.1f%%", pct)
				} else {
					pctStr = "  --.-%"
				}
				var fileStr string
				if totalFiles > 0 || scanning {
					if scanning {
						fileStr = fmt.Sprintf(" %d/%d+ 文件(扫描中)", compFiles, totalFiles)
					} else {
						fileStr = fmt.Sprintf(" %d/%d 文件", compFiles, totalFiles)
					}
				}
				speedStr := ""
				if speed > 0 {
					speedStr = "  " + core.FmtSize(speed) + "/s"
				}
				totalStr := "?"
				if total > 0 {
					totalStr = core.FmtSize(total)
				}
				fmt.Fprintf(w, "\r\033[K  [%s]%s  %s / %s%s", pctStr, fileStr, core.FmtSize(dl), totalStr, speedStr)
			}
		}
	}()
	return func() {
		close(done)
		wg.Wait()
	}
}

func printOutcome(w io.Writer, outcome core.JobOutcome, quiet bool) bool {
	switch outcome.Kind {
	case core.OutcomeCompleted:
		if !quiet {
			fmt.Fprintf(w, "  完成 %s (%s)\n", outcome.Path, core.FmtSize(outcome.Size))
		}
		return true
	case core.OutcomeFailed:
		fmt.Fprintf(w, "  失败：%s\n", outcome.Error)
		return false
	case core.OutcomePaused:
		fmt.Fprintln(w, "  已暂停")
		return false
	case core.OutcomeCancelled:
		fmt.Fprintln(w, "  已取消")
		return false
	default:
		fmt.Fprintf(w, "  已中止（%v）\n", outcome.Kind)
		return false
	}
}

func printProviders(w io.Writer) {
	all := core.ListProviders()
	fmt.Fprintf(w, "已加载 %d 个网盘插件：\n", len(all))
	for _, p := range all {
		var caps []string
		if _, ok := p.(core.ShareStreamProvider); ok {
			caps = append(caps, "stream")
		} else if _, ok := p.(core.ShareBatchProvider); ok {
			caps = append(caps, "batch")
		} else {
			caps = append(caps, "resolve")
		}
		if _, ok := p.(core.ShareTransferCleaner); ok {
			caps = append(caps, "cleanup")
		}
		fmt.Fprintf(w, "  %-12s  %-12s  [%s]\n", p.ID(), p.DisplayName(), strings.Join(caps, ", "))
	}
	if dir, ok := core.ExternalPluginsDir(); ok {
		fmt.Fprintf(w, "\n外部插件目录：%s\n", dir)
	}
}

func printHelp(w io.Writer, cfg RunConfig) {
	guiLine := ""
	if cfg.HasGUI {
		guiLine = "  --gui                  打开图形界面\n"
	}
	fmt.Fprintf(w, `QuickGet %s — 多线程下载器与网盘插件 CLI

用法:
  %s [选项] <URL>...
  %s --providers

通用选项:
  -d, --dir <path>       保存目录（默认系统下载目录）
  -o, --output <name>    自定义保存文件名或根目录名（单 URL 时可用）
  -c, --connections <N>  单文件并发连接数，1~64（默认 16）
  --limit <KiB/s>        全局限速（0 不限）
  --proxy <URL>          HTTP / SOCKS5 代理
  --ua <string>          自定义 User-Agent
  --referer <URL>        自定义 Referer
  -q, --quiet            静默模式（关闭实时进度刷新）
%s  -V, --version          显示版本号
  -h, --help             显示此帮助

网盘分享选项（支持内置百度/夸克及外部热插拔插件）:
  --provider <id>        显式指定网盘插件（默认按 URL 自动识别）
  --cookie <string>      网盘/HTTP Cookie（也可通过环境变量 QUICKGET_COOKIE 传入）
  --cookie-file <path>   从文件读取 Cookie（推荐，避免进入命令历史）
  --pwd <code>           网盘提取码（URL 已含 ?pwd= 时可省略；别名 --sekey）
  --remote-dir <path>    仅下载分享内的指定子目录
  网盘验证码会自动保存为临时图片，并在终端提示输入答案。
  --list                 仅枚举并列出分享内的文件清单与总大小，不下载
  --providers            列出所有已加载的内置与外部网盘插件
`, core.Version, cfg.ProgramName, cfg.ProgramName, guiLine)
}

// ErrInvalidArgs 可供外部检查参数错误。
var ErrInvalidArgs = errors.New("参数无效")
