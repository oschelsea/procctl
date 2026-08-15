// 进程控制器 —— 通用的进程启停管理工具，进程崩溃时自动重启。
package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"

	"procctl/cli"
	"procctl/config"
	"procctl/model"
	"procctl/process"
)

const (
	version             = "1.1.0"
	lockFileName        = ".procctl.lock"
	pidRegistryFileName = "pids.json"
)

func main() {
	setupLogging()

	configFile := "processes.yml"
	cleanupOnly := false
	daemonMode := false

	for _, arg := range os.Args[1:] {
		switch arg {
		case "--cleanup", "-c":
			cleanupOnly = true
		case "--daemon", "-d":
			daemonMode = true
		case "--help", "-h":
			printUsage()
			return
		case "--version", "-v":
			fmt.Println("procctl " + version)
			return
		default:
			if strings.HasPrefix(arg, "-") {
				fmt.Fprintf(os.Stderr, "错误：未知参数: %s\n\n", arg)
				printUsage()
				os.Exit(2)
			}
			configFile = arg
		}
	}

	// 确保数据目录存在（锁文件与 PID 注册表均存放于此）
	dir := dataDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Error("无法创建数据目录", "dir", dir, "err", err)
		fmt.Fprintf(os.Stderr, "错误：无法创建数据目录 %s: %v\n", dir, err)
		os.Exit(1)
	}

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

	if cleanupOnly {
		cleanupOnlyMode(configFile, registry)
		return
	}

	start(configFile, daemonMode, registry)
}

// printUsage 输出命令行用法说明。
func printUsage() {
	fmt.Println("procctl " + version + " —— 通用的进程启停管理工具")
	fmt.Println()
	fmt.Println("用法: procctl [config.yml] [选项]")
	fmt.Println()
	fmt.Println("选项:")
	fmt.Println("  -c, --cleanup    仅执行遗留进程清理，不启动进程控制器")
	fmt.Println("  -d, --daemon     以守护进程模式运行（无交互式命令行）")
	fmt.Println("  -h, --help       显示帮助信息")
	fmt.Println("  -v, --version    显示版本号")
	fmt.Println()
	fmt.Println("配置文件默认为当前目录下的 processes.yml。")
	fmt.Println("交互命令请在启动后输入 'help' 查看。")
}

func start(configFile string, daemonMode bool, registry *process.PidRegistry) {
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

	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupOrphanedProcesses(pm)

	autoRestarter := process.NewAutoRestarter(pm)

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
		autoRestarter.Stop()
		pm.Stop()
		closeLogWriter()
		os.Exit(0)
	}()

	pm.StartAll()
	autoRestarter.Start()
	go reportStatusLoop(pm)

	if daemonMode {
		daemonModeLoop()
		return
	}

	shell := cli.NewShell(pm, cleaner)
	shell.Run()

	autoRestarter.Stop()
	pm.Stop()
	closeLogWriter()
}

func cleanupOnlyMode(configFile string, registry *process.PidRegistry) {
	slog.Info("仅执行进程清理操作，配置文件: " + configFile)

	cfg, err := loadConfig(configFile)
	if err != nil {
		slog.Error("执行进程清理操作时发生错误", "err", err)
		fmt.Fprintf(os.Stderr, "错误：执行进程清理操作时发生错误: %v\n", err)
		os.Exit(1)
	}

	pm := process.NewProcessManager()
	pm.SetPidRegistry(registry)
	pm.Initialize(cfg.Processes)

	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupOrphanedProcesses(pm)

	slog.Info("进程清理操作完成，程序退出")
	closeLogWriter()
}

func loadConfig(configFile string) (*config.ControllerConfig, error) {
	return config.NewConfigLoader().LoadFromFile(configFile)
}

func daemonModeLoop() {
	slog.Info("进程控制器已在守护进程模式下启动")
	select {} // 阻塞主线程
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

// dataDir 返回数据目录（用于锁文件与 PID 注册表）。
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
