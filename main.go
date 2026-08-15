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

	"process-controller-go/cli"
	"process-controller-go/config"
	"process-controller-go/model"
	"process-controller-go/process"
)

const lockFileName = ".process-controller.lock"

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
		default:
			if !strings.HasPrefix(arg, "-") {
				configFile = arg
			}
		}
	}

	if cleanupOnly {
		cleanupOnlyMode(configFile)
		return
	}

	// 确保数据目录存在，否则锁文件无法创建
	dir := dataDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Error("无法创建数据目录", "dir", dir, "err", err)
		fmt.Fprintf(os.Stderr, "错误：无法创建数据目录 %s: %v\n", dir, err)
		os.Exit(1)
	}

	lock := flock.New(filepath.Join(dir, lockFileName))
	locked, err := lock.TryLock()
	if err != nil {
		slog.Error("获取进程锁失败", "err", err)
		fmt.Fprintf(os.Stderr, "错误：获取进程锁失败: %v\n", err)
		os.Exit(1)
	}
	if !locked {
		slog.Error("无法获取进程锁，当前目录下已有进程控制器实例在运行")
		fmt.Fprintln(os.Stderr, "错误：当前目录下已有进程控制器实例在运行，请先关闭后再启动")
		os.Exit(1)
	}
	defer func() { _ = lock.Unlock() }()

	start(configFile, daemonMode)
}

func start(configFile string, daemonMode bool) {
	slog.Debug(fmt.Sprintf("启动进程控制器，配置文件: %s, 守护进程模式: %v", configFile, daemonMode))

	cfg, err := loadConfig(configFile)
	if err != nil {
		slog.Error("启动进程控制器失败", "err", err)
		os.Exit(1)
	}

	pm := process.NewProcessManager()
	pm.Initialize(cfg.Processes)

	cleaner := process.NewProcessCleaner()
	cleaner.CleanupOrphanedProcesses(pm)

	autoRestarter := process.NewAutoRestarter(pm)

	// 信号处理
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		slog.Info("收到关闭信号，正在退出...")
		autoRestarter.Stop()
		pm.Stop()
		os.Exit(0)
	}()

	pm.StartAll()
	autoRestarter.Start()
	go reportStatusLoop(pm)

	if daemonMode {
		daemonModeLoop()
		return
	}

	shell := cli.NewShell(pm)
	shell.Run()

	autoRestarter.Stop()
	pm.Stop()
}

func cleanupOnlyMode(configFile string) {
	slog.Info("仅执行进程清理操作，配置文件: " + configFile)

	cfg, err := loadConfig(configFile)
	if err != nil {
		slog.Error("执行进程清理操作时发生错误", "err", err)
		os.Exit(1)
	}

	pm := process.NewProcessManager()
	pm.Initialize(cfg.Processes)

	cleaner := process.NewProcessCleaner()
	cleaner.CleanupOrphanedProcesses(pm)

	slog.Info("进程清理操作完成，程序退出")
}

func loadConfig(configFile string) (*config.ControllerConfig, error) {
	loader := config.NewConfigLoader()
	if _, err := os.Stat(configFile); err == nil {
		return loader.LoadFromFile(configFile)
	}
	return loader.LoadFromResource(configFile)
}

func daemonModeLoop() {
	slog.Info("进程控制器已在守护进程模式下启动")
	select {} // 阻塞主线程
}

func reportStatusLoop(pm *process.ProcessManager) {
	time.Sleep(60 * time.Second)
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

// dataDir 返回数据目录（用于锁文件）。
func dataDir() string {
	if v := os.Getenv("dataDir"); v != "" {
		return v
	}
	return "data"
}

// setupLogging 配置日志输出：同时输出到控制台和文件（默认 logs/process-controller.log）。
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
	consoleHandler := slog.NewTextHandler(os.Stdout, opts)

	logDir := os.Getenv("loggingDir")
	if logDir == "" {
		logDir = "logs"
	}
	fileHandler := slog.NewTextHandler(
		newSizeRollingWriter(logDir, "process-controller", 32*1024*1024, 20),
		opts,
	)

	slog.SetDefault(slog.New(slog.NewMultiHandler(consoleHandler, fileHandler)))
}
