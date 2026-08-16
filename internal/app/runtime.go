// Package app 提供进程控制器运行期逻辑：实例锁、受管进程编排、状态持久化、
// 控制文件监听与优雅关闭，供 main 入口与开机自启服务复用。
package app

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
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
	// LockFileName 数据目录中的实例锁文件名。
	LockFileName = ".procctl.lock"
	// PidRegistryFileName 数据目录中的 PID 注册表文件名。
	PidRegistryFileName = "pids.json"
	// StatusFileName 数据目录中的状态文件名。
	StatusFileName = "status.json"
	// ControlFileName 数据目录中的控制命令文件名。
	ControlFileName = "control"
)

// RunController 以交互模式或前台守护模式运行控制器（持有实例锁）。
func RunController(configFile string, daemonMode bool, dir string) {
	lock := flock.New(filepath.Join(dir, LockFileName))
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

	start(configFile, daemonMode, dir)
}

// ControllerRuntime 控制器运行期资源与优雅关闭逻辑。
type ControllerRuntime struct {
	pm            *process.ProcessManager
	sw            *StatusWriter
	autoRestarter *process.AutoRestarter

	startOnce    sync.Once
	startDone    chan struct{}
	shutdownOnce sync.Once

	// reportStopCh 用于停止状态报告协程
	reportStopCh chan struct{}
}

// NewControllerRuntime 加载配置、初始化管理器、状态文件、清理器与自动重启服务。
func NewControllerRuntime(configFile, dir string) (*ControllerRuntime, error) {
	cfg, err := LoadConfig(configFile)
	if err != nil {
		return nil, err
	}

	registry := process.NewPidRegistry(filepath.Join(dir, PidRegistryFileName))
	pm := process.NewProcessManager()
	pm.SetPidRegistry(registry)
	pm.Initialize(cfg.Processes)

	sw := NewStatusWriter(pm, filepath.Join(dir, StatusFileName), configFile)
	sw.Start()

	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupOrphanedProcesses(pm)

	autoRestarter := process.NewAutoRestarter(pm)

	rt := &ControllerRuntime{
		pm:            pm,
		sw:            sw,
		autoRestarter: autoRestarter,
		startDone:     make(chan struct{}),
		reportStopCh:  make(chan struct{}),
	}
	return rt, nil
}

// StartProcesses 启动全部受管进程并进入运行阶段（幂等）。
func (rt *ControllerRuntime) StartProcesses() {
	rt.startOnce.Do(func() {
		rt.pm.StartAll()
		rt.sw.SetState("RUNNING")
		rt.autoRestarter.Start()
		go func() {
			defer recoverPanic("状态报告")
			reportStatusLoop(rt.pm, rt.reportStopCh)
		}()
		close(rt.startDone)
	})
}

// DoShutdown 执行优雅关闭（信号、控制文件与服务停止共用，保证只执行一次）。
func (rt *ControllerRuntime) DoShutdown() {
	rt.shutdownOnce.Do(func() {
		// 服务模式下启动在独立 goroutine 中执行；等待启动完成可避免 stop 与仍在进行的启动竞态
		select {
		case <-rt.startDone:
		case <-time.After(30 * time.Second):
			slog.Warn("等待进程启动完成超时，继续执行关闭")
		}
		// 停止状态报告协程
		close(rt.reportStopCh)
		rt.sw.SetState("STOPPING")
		rt.autoRestarter.Stop()
		rt.pm.Stop()
		rt.sw.WriteFinal()
		CloseLogWriter()
	})
}

// start 组装信号处理、控制文件监听与交互式 Shell 的运行流程。
func start(configFile string, daemonMode bool, dir string) {
	defer recoverPanic("控制器主流程")

	rt, err := NewControllerRuntime(configFile, dir)
	if err != nil {
		slog.Error("启动进程控制器失败", "err", err)
		fmt.Fprintf(os.Stderr, "错误：启动进程控制器失败: %v\n", err)
		os.Exit(1)
	}

	shutdownCh := make(chan string, 2)

	// 信号处理：第一个信号触发优雅退出；再次收到信号则强制退出
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		defer recoverPanic("信号处理")
		sig := <-sigCh
		slog.Info(fmt.Sprintf("收到关闭信号 %s，正在退出...", sig))
		go func() {
			defer recoverPanic("强制退出信号处理")
			sig2 := <-sigCh
			slog.Warn(fmt.Sprintf("再次收到信号 %s，强制退出", sig2))
			os.Exit(1)
		}()
		if daemonMode {
			shutdownCh <- "信号"
			return
		}
		rt.DoShutdown()
		os.Exit(0)
	}()

	rt.StartProcesses()

	if daemonMode {
		go func() {
			defer recoverPanic("控制文件监听")
			controlLoop(filepath.Join(dir, ControlFileName), rt.pm, rt.autoRestarter, rt.sw, shutdownCh)
		}()
		slog.Info("进程控制器已在守护进程模式下启动")
		reason := <-shutdownCh
		slog.Info(fmt.Sprintf("开始优雅关闭（触发: %s）", reason))
		rt.DoShutdown()
		return
	}

	shell := cli.NewShell(rt.pm)
	shell.Run()
	rt.DoShutdown()
}

// LoadConfig 加载控制器配置文件。
func LoadConfig(configFile string) (*config.ControllerConfig, error) {
	return config.NewConfigLoader().LoadFromFile(configFile)
}

// recoverPanic 兜底捕获 panic 并将堆栈写入结构化日志。
// 守护进程模式下 stdout/stderr 被丢弃，若无兜底则 panic 信息会丢失。
func recoverPanic(scope string) {
	if r := recover(); r != nil {
		slog.Error("捕获到未处理 panic",
			"scope", scope,
			"panic", r,
			"stack", string(debug.Stack()),
		)
	}
}

// reportStatusLoop 启动 60 秒后输出首次状态报告，之后每 10 分钟输出一次。
// 收到 stopCh 信号后退出。
func reportStatusLoop(pm *process.ProcessManager, stopCh <-chan struct{}) {
	select {
	case <-stopCh:
		return
	case <-time.After(60 * time.Second):
	}
	reportStatus(pm)
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			reportStatus(pm)
		}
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

// DataDir 返回数据目录（用于锁文件、PID 注册表、状态文件与控制文件）。
func DataDir() string {
	if v := os.Getenv("dataDir"); v != "" {
		return v
	}
	return "data"
}
