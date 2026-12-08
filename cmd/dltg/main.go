package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/pluto/dltg/internal/config"
	"github.com/pluto/dltg/internal/httpapi"
	"github.com/pluto/dltg/internal/lock"
	"github.com/pluto/dltg/internal/nativehost"
	"github.com/pluto/dltg/internal/service"
	"github.com/pluto/dltg/internal/tgclient"
)

const plistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.pluto.dltg</string>
    <key>ProgramArguments</key>
    <array>
        <string>{{.BinPath}}</string>
        <string>serve</string>
        <string>--config</string>
        <string>{{.ConfigPath}}</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>ThrottleInterval</key>
    <integer>10</integer>
    <key>StandardOutPath</key>
    <string>{{.LogDir}}/dltg.out.log</string>
    <key>StandardErrorPath</key>
    <string>{{.LogDir}}/dltg.err.log</string>
</dict>
</plist>
`

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(2)
	}

	sub := os.Args[1]
	args := os.Args[2:]
	var err error

	switch sub {
	case "login":
		err = runLogin(args)
	case "target":
		err = runTarget(args)
	case "serve":
		err = runServe(args)
	case "send":
		err = runSend(args)
	case "status":
		err = runStatus(args)
	case "plist":
		err = runPlist(args)
	case "native-host":
		err = runNativeHost(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		if strings.HasPrefix(sub, "chrome-extension://") {
			err = runNativeHost(nil)
			break
		}
		fmt.Fprintf(os.Stderr, "未知子命令: %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`dltg - 本机常驻 Telegram 个人账号单向发送代理

用法:
  dltg login [--config <path>]             交互式配置、登录 Telegram 并绑定唯一接收账号
  dltg target set [<query>] [--config ...] 重新绑定唯一接收账号（@username / user_id / me）
  dltg serve [--config <path>]             启动本地常驻代理服务
  dltg send [flags] [text...]              通过本地代理发送消息或图片/文件
  dltg status [--config <path>] [--json]   查询本地代理运行状态
  dltg plist [--install] [flags]           生成或安装 macOS launchd LaunchAgent 配置
  dltg native-host [--install] [flags]     运行或安装 Chrome Native Messaging Host

send 常用参数:
  --file <path>          发送本地图片或文件（缺省则发送纯文本/富文本）
  --kind <mode>          auto | photo | document（默认 auto）
  --parse-mode <mode>    plain | markdown | html（默认 plain）
  --silent               静音发送
  --preview              允许链接网页预览（默认关闭）
  --key <idempotency>    幂等去重键
  --config <path>        指定配置文件路径（或使用环境变量 DLTG_URL / DLTG_TOKEN）
`)
}

func runLogin(args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfgPath, err := config.ResolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}

	reader := bufio.NewReader(os.Stdin)
	cfg, err := loadOrInitConfig(cfgPath, reader, os.Stdout)
	if err != nil {
		return err
	}

	lockPath := config.DefaultLockPath(cfg.Telegram.SessionPath)
	fl, err := lock.Acquire(lockPath)
	if err != nil {
		if errors.Is(err, lock.ErrAlreadyLocked) {
			return fmt.Errorf("检测到另一个 dltg 实例正在运行（%s），请先停止常驻服务后再执行 login", lockPath)
		}
		return err
	}
	defer func() { _ = fl.Release() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := tgclient.RunInteractiveLogin(ctx, cfg, reader, os.Stdout); err != nil {
		return err
	}
	if err := cfg.ValidateForServe(); err != nil {
		return fmt.Errorf("配置尚不完整: %w", err)
	}
	if err := config.SaveAtomic(cfgPath, cfg); err != nil {
		return err
	}

	fmt.Fprintf(os.Stdout, "\n配置已保存（权限 0600）: %s\n", cfgPath)
	fmt.Fprintf(os.Stdout, "本地监听地址: %s\n", cfg.Listen)
	fmt.Fprintf(os.Stdout, "Bearer Token 已写入上述配置文件中的 auth_token 字段。\n")
	fmt.Fprintf(os.Stdout, "下一步：\n  1) 前台试跑: dltg serve --config %s\n  2) 安装开机自启: dltg plist --install\n", cfgPath)
	return nil
}

func loadOrInitConfig(cfgPath string, reader *bufio.Reader, out io.Writer) (*config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err == nil {
		if perr := config.CheckFilePermissions(cfgPath); perr != nil {
			fmt.Fprintf(out, "警告: %v\n", perr)
		}
		if strings.TrimSpace(cfg.AuthToken) == "" {
			tok, gerr := config.GenerateToken()
			if gerr != nil {
				return nil, gerr
			}
			cfg.AuthToken = tok
		}
		return cfg, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	cfg, err = config.Default()
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "未找到配置文件，将引导创建新配置：%s\n\n", cfgPath)

	for cfg.Telegram.APIID <= 0 {
		fmt.Fprint(out, "请输入 Telegram api_id（在 https://my.telegram.org 申请）: ")
		line, rerr := reader.ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		id, perr := strconv.Atoi(strings.TrimSpace(line))
		if perr != nil || id <= 0 {
			fmt.Fprintln(out, "api_id 必须为正整数。")
			if errors.Is(rerr, io.EOF) {
				return nil, io.EOF
			}
			continue
		}
		cfg.Telegram.APIID = id
	}

	for strings.TrimSpace(cfg.Telegram.APIHash) == "" {
		fmt.Fprint(out, "请输入 Telegram api_hash: ")
		line, rerr := reader.ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		cfg.Telegram.APIHash = strings.TrimSpace(line)
		if cfg.Telegram.APIHash == "" && errors.Is(rerr, io.EOF) {
			return nil, io.EOF
		}
	}

	for {
		fmt.Fprint(out, "请输入本机代理 URL（如 socks5://127.0.0.1:7890 或 http://127.0.0.1:7890，直接回车表示直连）: ")
		line, rerr := reader.ReadString('\n')
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return nil, rerr
		}
		proxyURL := strings.TrimSpace(line)
		if verr := config.ValidateProxyURL(proxyURL); verr != nil {
			fmt.Fprintf(out, "代理格式无效: %v\n", verr)
			if errors.Is(rerr, io.EOF) {
				return nil, verr
			}
			continue
		}
		cfg.Telegram.ProxyURL = proxyURL
		break
	}

	fmt.Fprintf(out, "请输入本地 API 监听地址（默认 %s，支持 unix:///路径）: ", config.DefaultListen)
	line, _ := reader.ReadString('\n')
	if l := strings.TrimSpace(line); l != "" {
		if err := config.ValidateListen(l); err != nil {
			return nil, err
		}
		cfg.Listen = l
	}

	tok, err := config.GenerateToken()
	if err != nil {
		return nil, err
	}
	cfg.AuthToken = tok
	return cfg, nil
}

func runTarget(args []string) error {
	if len(args) < 1 || args[0] != "set" {
		return errors.New("用法: dltg target set [<@username|user_id|me>] [--config <path>]")
	}
	fs := flag.NewFlagSet("target set", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	query := strings.TrimSpace(strings.Join(fs.Args(), " "))

	cfgPath, err := config.ResolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}

	fl, err := lock.Acquire(config.DefaultLockPath(cfg.Telegram.SessionPath))
	if err != nil {
		if errors.Is(err, lock.ErrAlreadyLocked) {
			return errors.New("检测到另一个 dltg 实例正在运行，请先停止服务再切换绑定目标")
		}
		return err
	}
	defer func() { _ = fl.Release() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := tgclient.RunInteractiveTargetBind(ctx, cfg, query, os.Stdin, os.Stdout); err != nil {
		return err
	}
	if err := config.SaveAtomic(cfgPath, cfg); err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "已更新唯一目标账号为: %s (@%s, user_id=%d)\n", cfg.Target.DisplayName, cfg.Target.UsernameSnapshot, cfg.Target.UserID)
	fmt.Fprintln(os.Stdout, "若使用 launchd 常驻，请重启服务使其生效: launchctl kickstart -k gui/$(id -u)/com.pluto.dltg")
	return nil
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfgPath, err := config.ResolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}
	if err := config.CheckFilePermissions(cfgPath); err != nil {
		return err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if err := cfg.ValidateForServe(); err != nil {
		return err
	}
	if _, err := os.Stat(cfg.Telegram.SessionPath); err == nil {
		if err := config.CheckFilePermissions(cfg.Telegram.SessionPath); err != nil {
			return err
		}
	}

	fl, err := lock.Acquire(config.DefaultLockPath(cfg.Telegram.SessionPath))
	if err != nil {
		return err
	}
	defer func() { _ = fl.Release() }()

	logger := log.New(os.Stdout, "", log.LstdFlags)
	mgr, err := tgclient.NewManager(cfg, logger)
	if err != nil {
		return err
	}

	disp := service.NewDispatcher(mgr, service.DispatcherOptions{
		IntervalSeconds: cfg.RateLimit.IntervalSeconds,
		Burst:           cfg.RateLimit.Burst,
		QueueCapacity:   cfg.RateLimit.QueueCapacity,
	})

	tgCtx, tgCancel := context.WithCancel(context.Background())
	defer tgCancel()
	tgDone := make(chan struct{})
	go func() {
		defer close(tgDone)
		mgr.Run(tgCtx)
	}()

	dispCtx, dispCancel := context.WithCancel(context.Background())
	defer dispCancel()
	disp.Start(dispCtx)

	srv := httpapi.NewServer(cfg.Listen, cfg.AuthToken, cfg.MaxMediaBytes, disp, logger)
	if err := srv.Start(); err != nil {
		dispCancel()
		tgCancel()
		return err
	}

	logger.Printf("[dltg] serving on %s (pinned target user_id=%d)", srv.Addr(), cfg.Target.UserID)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	logger.Printf("[dltg] received signal %s, shutting down...", sig)

	// 1. 停止接收新 HTTP/UDS 请求
	httpShutCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := srv.Shutdown(httpShutCtx); err != nil {
		logger.Printf("[dltg] http shutdown warning: %v", err)
	}
	httpCancel()

	// 2. 在 5 秒有界时间内排空在途队列任务
	dispShutCtx, dispShutCancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := disp.Shutdown(dispShutCtx); err != nil {
		logger.Printf("[dltg] dispatcher drain timed out (%v), forcing worker stop", err)
		dispCancel()
	}
	dispShutCancel()

	// 3. 停止 MTProto 客户端并等待连接协程收尾
	tgCancel()
	select {
	case <-tgDone:
	case <-time.After(3 * time.Second):
	}
	logger.Printf("[dltg] shutdown complete")
	return nil
}

func runSend(args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径")
	fileFlag := fs.String("file", "", "待发送本地图片或文件路径")
	kindFlag := fs.String("kind", "auto", "媒体发送方式: auto | photo | document")
	parseMode := fs.String("parse-mode", "plain", "文本格式: plain | markdown | html")
	silentFlag := fs.Bool("silent", false, "静音发送")
	previewFlag := fs.Bool("preview", false, "开启链接网页预览")
	keyFlag := fs.String("key", "", "幂等去重键 (idempotency_key)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := buildClientFromFlags(*cfgFlag)
	if err != nil {
		return err
	}

	text := strings.Join(fs.Args(), " ")
	if text == "" && *fileFlag == "" {
		// 未传入位置参数且无附件时，从标准输入读取
		stat, serr := os.Stdin.Stat()
		if serr == nil && (stat.Mode()&os.ModeCharDevice) == 0 {
			b, rerr := io.ReadAll(io.LimitReader(os.Stdin, 256*1024))
			if rerr != nil {
				return fmt.Errorf("read stdin: %w", rerr)
			}
			text = strings.TrimRight(string(b), "\r\n")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	var res *service.SendResult
	if *fileFlag != "" {
		filePath, ferr := config.ExpandHome(*fileFlag)
		if ferr != nil {
			return ferr
		}
		res, err = client.SendMedia(ctx, filePath, httpapi.SendMediaOptions{
			Kind:           *kindFlag,
			Caption:        text,
			ParseMode:      *parseMode,
			Silent:         *silentFlag,
			IdempotencyKey: *keyFlag,
		})
	} else {
		if strings.TrimSpace(text) == "" {
			return errors.New("请提供消息文本（参数或标准输入），或通过 --file 指定待发送文件")
		}
		disablePreview := !*previewFlag
		res, err = client.SendText(ctx, httpapi.SendMessagePayload{
			Text:           text,
			ParseMode:      *parseMode,
			Silent:         *silentFlag,
			DisablePreview: &disablePreview,
			IdempotencyKey: *keyFlag,
		})
	}
	if err != nil {
		return err
	}

	fmt.Printf("已发送: message_id=%d date=%d deduplicated=%v\n", res.MessageID, res.Date, res.Deduplicated)
	return nil
}

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径")
	jsonOut := fs.Bool("json", false, "以原始 JSON 输出")
	if err := fs.Parse(args); err != nil {
		return err
	}

	client, err := buildClientFromFlags(*cfgFlag)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := client.Status(ctx)
	if err != nil {
		return err
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}

	fmt.Printf("服务可用: %v\n", st.OK)
	fmt.Printf("认证状态: %s (MTProto 连接: %v)\n", st.AuthStatus, st.MTProtoConnected)
	fmt.Printf("锁定目标: %s (@%s, user_id=%d)\n", st.Target.DisplayName, st.Target.Username, st.Target.UserID)
	fmt.Printf("发送队列: %d / %d\n", st.Queue.Pending, st.Queue.Capacity)
	fmt.Printf("限流冷却: %v (retry_after=%ds)\n", st.RateLimit.CoolingDown, st.RateLimit.RetryAfterSeconds)
	if st.LastError != "" {
		fmt.Printf("最近错误: %s\n", st.LastError)
	}
	return nil
}

func buildClientFromFlags(cfgFlag string) (*httpapi.Client, error) {
	envURL := strings.TrimSpace(os.Getenv("DLTG_URL"))
	envTok := strings.TrimSpace(os.Getenv("DLTG_TOKEN"))
	if envURL != "" && envTok != "" {
		return httpapi.NewClient(envURL, envTok), nil
	}

	cfgPath, err := config.ResolveConfigPath(cfgFlag)
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %q 失败（也可设置环境变量 DLTG_URL 与 DLTG_TOKEN）: %w", cfgPath, err)
	}
	urlStr := envURL
	if urlStr == "" {
		urlStr = cfg.Listen
	}
	tok := envTok
	if tok == "" {
		tok = cfg.AuthToken
	}
	return httpapi.NewClient(urlStr, tok), nil
}

func runPlist(args []string) error {
	fs := flag.NewFlagSet("plist", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径")
	binFlag := fs.String("bin", "", "dltg 可执行文件绝对路径（默认自动探测当前可执行文件）")
	installFlag := fs.Bool("install", false, "写入 ~/Library/LaunchAgents/com.pluto.dltg.plist")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfgPath, err := config.ResolveConfigPath(*cfgFlag)
	if err != nil {
		return err
	}
	absCfg, err := filepath.Abs(cfgPath)
	if err != nil {
		return err
	}

	absBin, err := resolveBinaryPath(*binFlag)
	if err != nil {
		return err
	}

	logDir, err := config.DefaultLogDir()
	if err != nil {
		return err
	}

	tmpl, err := template.New("plist").Parse(plistTemplate)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	err = tmpl.Execute(&out, struct {
		BinPath    string
		ConfigPath string
		LogDir     string
	}{
		BinPath:    absBin,
		ConfigPath: absCfg,
		LogDir:     logDir,
	})
	if err != nil {
		return err
	}

	if !*installFlag {
		fmt.Print(out.String())
		return nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return fmt.Errorf("create log directory %q: %w", logDir, err)
	}
	agentsDir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		return fmt.Errorf("create LaunchAgents directory: %w", err)
	}
	plistPath := filepath.Join(agentsDir, "com.pluto.dltg.plist")
	if err := os.WriteFile(plistPath, out.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write plist %q: %w", plistPath, err)
	}

	fmt.Printf("已安装 LaunchAgent plist: %s\n", plistPath)
	fmt.Printf("日志目录: %s\n", logDir)
	fmt.Println("常用 launchd 管理命令：")
	fmt.Printf("  加载并启动: launchctl bootstrap gui/$(id -u) %s\n", plistPath)
	fmt.Println("  重启服务:   launchctl kickstart -k gui/$(id -u)/com.pluto.dltg")
	fmt.Printf("  停止并卸载: launchctl bootout gui/$(id -u) %s\n", plistPath)
	return nil
}

func resolveBinaryPath(binFlag string) (string, error) {
	binPath := strings.TrimSpace(binFlag)
	if binPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve executable path: %w", err)
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		binPath = exe
	} else {
		expanded, err := config.ExpandHome(binPath)
		if err != nil {
			return "", err
		}
		binPath = expanded
	}
	return filepath.Abs(binPath)
}

type configErrorClient struct {
	err error
}

func (c configErrorClient) domainErr() error {
	return &service.DomainError{
		Code:    service.ErrorCode("CONFIG_ERROR"),
		Message: fmt.Sprintf("读取 dltg 配置失败: %v", c.err),
	}
}

func (c configErrorClient) Status(context.Context) (*service.StatusResponse, error) {
	return nil, c.domainErr()
}

func (c configErrorClient) SendText(context.Context, httpapi.SendMessagePayload) (*service.SendResult, error) {
	return nil, c.domainErr()
}

func runNativeHost(args []string) error {
	fs := flag.NewFlagSet("native-host", flag.ContinueOnError)
	cfgFlag := fs.String("config", "", "配置文件路径（仅用于手动 stdio 调试）")
	installFlag := fs.Bool("install", false, "安装 Chrome/Chromium NativeMessagingHosts manifest")
	uninstallFlag := fs.Bool("uninstall", false, "卸载 NativeMessagingHosts manifest")
	browserFlag := fs.String("browser", "chrome", "目标浏览器: chrome | chromium | brave | edge | arc")
	extIDFlag := fs.String("extension-id", nativehost.DefaultExtensionID, "允许的 Chrome 扩展 ID（支持逗号分隔多个）")
	binFlag := fs.String("bin", "", "dltg 可执行文件绝对路径（默认自动探测当前可执行文件）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *installFlag && *uninstallFlag {
		return errors.New("--install 与 --uninstall 不能同时指定")
	}

	if *installFlag || *uninstallFlag {
		if strings.TrimSpace(*cfgFlag) != "" {
			return errors.New("安装或卸载 Native Messaging Host 时不支持指定 --config（Chrome 启动宿主时默认读取 ~/.config/dltg/config.toml 或环境变量 DLTG_CONFIG）")
		}
		if *uninstallFlag {
			removedPath, err := nativehost.UninstallManifest(*browserFlag)
			if err != nil {
				return err
			}
			fmt.Printf("已卸载 Native Messaging Host manifest: %s\n", removedPath)
			return nil
		}

		absBin, err := resolveBinaryPath(*binFlag)
		if err != nil {
			return err
		}
		extIDs := strings.Split(*extIDFlag, ",")
		installedPath, err := nativehost.InstallManifest(*browserFlag, absBin, extIDs)
		if err != nil {
			return err
		}
		fmt.Printf("已安装 Native Messaging Host manifest: %s\n", installedPath)
		fmt.Printf("宿主可执行文件: %s\n", absBin)
		fmt.Printf("允许扩展来源: chrome-extension://%s/\n", strings.Join(nonEmptyTrimmed(extIDs), "/, chrome-extension://"))
		fmt.Println("下一步：在 Chrome 打开 chrome://extensions，开启开发者模式并「加载已解压的扩展程序」选择仓库中的 extensions/chrome 目录。")
		return nil
	}

	var client nativehost.Client
	httpClient, err := buildClientFromFlags(*cfgFlag)
	if err != nil {
		client = configErrorClient{err: err}
	} else {
		client = httpClient
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return nativehost.ServeStdio(ctx, os.Stdin, os.Stdout, client)
}

func nonEmptyTrimmed(items []string) []string {
	out := make([]string, 0, len(items))
	for _, s := range items {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}
