// 进程控制器 —— 通用的进程启停管理工具，进程崩溃时自动重启。
package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gofrs/flock"

	"procctl/cli"
	"procctl/config"
	"procctl/model"
	"procctl/process"
)

const (
	version             = "1.2.0"
	lockFileName        = ".procctl.lock"
	pidRegistryFileName = "pids.json"
)

// options 解析后的命令行选项。
type options struct {
	configFile string
	operation  string // "" / start / stop / status / restart
	daemonMode bool
	force      bool
	help       bool
	version    bool
}

// parseArgs 解析命令行参数。
// 兼容两种风格：procctl [config.yml] [--daemon]、procctl start|stop|status|restart [config.yml]。
func parseArgs(args []string) (*options, error) {
	opts := &options{configFile: "processes.yml"}
	for _, arg := range args {
		switch arg {
		case "--daemon", "-d":
			opts.daemonMode = true
		case "--force":
			opts.force = true
		case "--help", "-h":
			opts.help = true
		case "--version", "-v":
			opts.version = true
		case "start", "stop", "status", "restart":
			opts.operation = arg
		default:
			if strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("未知参数: %s", arg)
			}
			opts.configFile = arg
		}
	}
	return opts, nil
}

func main() {
	setupLogging()

	opts, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n\n", err)
		printUsage()
		os.Exit(2)
	}
	if opts.help {
		printUsage()
		return
	}
	if opts.version {
		fmt.Println("procctl " + version)
		return
	}

	dir := dataDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Error("无法创建数据目录", "dir", dir, "err", err)
		fmt.Fprintf(os.Stderr, "错误：无法创建数据目录 %s: %v\n", dir, err)
		os.Exit(1)
	}

	// 运维操作（start/stop/status/restart）不需要持有实例锁，各自处理并发判断
	switch opts.operation {
	case "start":
		os.Exit(runStartOperation(opts.configFile, dir))
	case "stop":
		os.Exit(runStopOperation(opts.configFile, dir, opts.force))
	case "status":
		os.Exit(runStatusOperation(dir))
	case "restart":
		os.Exit(runRestartOperation(opts.configFile, dir, opts.force))
	default:
		runController(opts.configFile, opts.daemonMode, dir)
	}
}

// printUsage 输出命令行用法说明。
func printUsage() {
	fmt.Println("procctl " + version + " —— 通用的进程启停管理工具")
	fmt.Println()
	fmt.Println("用法:")
	fmt.Println("  procctl [config.yml]                前台交互模式运行控制器")
	fmt.Println("  procctl [config.yml] --daemon       前台守护进程模式运行（调试用）")
	fmt.Println("  procctl start [config.yml]          后台启动控制器并等待就绪（推荐）")
	fmt.Println("  procctl stop [config.yml] [--force] 优雅停止控制器及所有受管进程")
	fmt.Println("  procctl restart [config.yml]        重启控制器")
	fmt.Println("  procctl status                      查看控制器与进程状态")
	fmt.Println("  procctl --help | --version          帮助 / 版本号")
	fmt.Println()
	fmt.Println("配置文件默认为当前目录下的 processes.yml；数据目录默认为 data/。")
	fmt.Println("交互模式下输入 'help' 查看可用命令。")
}

// runController 以交互模式或前台守护模式运行控制器（持有实例锁）。
func runController(configFile string, daemonMode bool, dir string) {
	// 文件锁由主程序与 --cleanup 共用：清理操作会终止本控制器启动的进程，
	// 若控制器正在运行则拒绝执行，防止从外部误杀正在管理的进程。
	lock := flock.New(filepath.Join(dir, lockFileName))
	locked, err := lock.TryLock()
	if err != nil {
		slog.Error("获取进程锁失败", "err", err)
		fmt.Fprintf(os.Stderr, "错误：获取进程锁失败: %v\n", err)
		os.Exit(1)
	}
	if !locked {
		slog.Error("无法获取进程锁，当前目录下已有进程控制器实例在运行")
		fmt.Fprintln(os.Stderr, "错误：当前目录下已有进程控制器实例在运行，请先关闭后再启动（清理操作同理）")
		os.Exit(1)
	}
	defer func() { _ = lock.Unlock() }()

	registry := process.NewPidRegistry(filepath.Join(dir, pidRegistryFileName))
	start(configFile, daemonMode, registry, dir)
}

func start(configFile string, daemonMode bool, registry *process.PidRegistry, dir string) {
	slog.Debug(fmt.Sprintf("启动进程控制器，配置文件: %s, 守护进程模式: %v", configFile, daemonMode))

	cfg, err := loadConfig(configFile)
	if err != nil {
		slog.Error("启动进程控制器失败", "err", err)
		fmt.Fprintf(os.Stderr, "错误：启动进程控制器失败: %v\n", err)
		os.Exit(1)
	}

	pm := process.NewProcessManager()
	pm.SetPidRegistry(registry)
	pm.Initialize(cfg.Processes)

	// 状态文件：启动后立即写入一次，供 start 操作尽快感知控制器已运行
	sw := newStatusWriter(pm, filepath.Join(dir, statusFileName), configFile)
	sw.Start()

	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupOrphanedProcesses(pm)

	autoRestarter := process.NewAutoRestarter(pm)

	// 统一的优雅关闭流程（信号与控制命令共用，保证只执行一次）
	var shutdownOnce sync.Once
	doShutdown := func() {
		shutdownOnce.Do(func() {
			sw.SetState("STOPPING")
			autoRestarter.Stop()
			pm.Stop()
			sw.WriteFinal()
			closeLogWriter()
		})
	}

	shutdownCh := make(chan string, 2)

	// 信号处理：第一个信号触发优雅退出；再次收到信号则强制退出
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		slog.Info(fmt.Sprintf("收到关闭信号 %s，正在退出...", sig))
		go func() {
			sig2 := <-sigCh
			slog.Warn(fmt.Sprintf("再次收到信号 %s，强制退出", sig2))
			os.Exit(1)
		}()
		if daemonMode {
			shutdownCh <- "信号"
			return
		}
		doShutdown()
		os.Exit(0)
	}()

	pm.StartAll()
	sw.SetState("RUNNING")
	autoRestarter.Start()
	go reportStatusLoop(pm)

	if daemonMode {
		go controlLoop(filepath.Join(dir, controlFileName), pm, autoRestarter, sw, shutdownCh)
		slog.Info("进程控制器已在守护进程模式下启动")
		reason := <-shutdownCh
		slog.Info(fmt.Sprintf("开始优雅关闭（触发: %s）", reason))
		doShutdown()
		return
	}

	shell := cli.NewShell(pm)
	shell.Run()
	doShutdown()
}

func loadConfig(configFile string) (*config.ControllerConfig, error) {
	return config.NewConfigLoader().LoadFromFile(configFile)
}

// reportStatusLoop 启动 60 秒后输出首次状态报告，之后每 10 分钟输出一次。
func reportStatusLoop(pm *process.ProcessManager) {
	time.Sleep(60 * time.Second)
	reportStatus(pm)
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		reportStatus(pm)
	}
}

func reportStatus(pm *process.ProcessManager) {
	total, running, crashed := 0, 0, 0
	var runningNames, crashedNames []string
	for _, p := range pm.GetAllProcesses() {
		if !p.Config().IsEnabled() {
			continue
		}
		total++
		switch p.GetStatus() {
		case model.Running:
			running++
			runningNames = append(runningNames, p.Config().Name)
		case model.Crashed:
			crashed++
			crashedNames = append(crashedNames, p.Config().Name)
		}
	}
	slog.Info(fmt.Sprintf("状态报告 - 总进程数: %d, 运行中: %d, [%s], 已崩溃: %d, [%s]",
		total, running, strings.Join(runningNames, ", "), crashed, strings.Join(crashedNames, ", ")))
}

// dataDir 返回数据目录（用于锁文件、PID 注册表、状态文件与控制文件）。
func dataDir() string {
	if v := os.Getenv("dataDir"); v != "" {
		return v
	}
	return "data"
}

// setupLogging 配置日志输出：同时输出到控制台（stderr）和文件（默认 logs/procctl.log）。
// 控制台日志走 stderr，避免与交互式命令行的 stdout 输出互相干扰。
func setupLogging() {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	consoleHandler := slog.NewTextHandler(os.Stderr, opts)

	logDir := os.Getenv("loggingDir")
	if logDir == "" {
		logDir = "logs"
	}
	logWriter = newSizeRollingWriter(logDir, "procctl", 32*1024*1024, 20)
	fileHandler := slog.NewTextHandler(logWriter, opts)

	slog.SetDefault(slog.New(slog.NewMultiHandler(consoleHandler, fileHandler)))
}

var logWriter *sizeRollingWriter

// closeLogWriter 关闭日志文件句柄。
func closeLogWriter() {
	if logWriter != nil {
		_ = logWriter.Close()
	}
}
