// Package app 提供进程控制器运行期逻辑：实例锁、受管进程编排、状态持久化、
// 本机 RPC 与优雅关闭，供 main 入口与开机自启服务复用。
package app

import (
	"context"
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
	"procctl/internal/localrpc"
	"procctl/process"
)

const (
	// LockFileName 数据目录中的实例锁文件名。
	LockFileName = ".procctl.lock"
	// PidRegistryFileName 数据目录中的 PID 注册表文件名。
	PidRegistryFileName = "pids.json"
	// StatusFileName 数据目录中的状态文件名。
	StatusFileName = "status.json"
)

// RunController 以交互模式或前台守护模式运行控制器（持有实例锁），返回进程退出码。
func RunController(configFile string, daemonMode bool, dir string) int {
	lock := flock.New(filepath.Join(dir, LockFileName))
	locked, err := lock.TryLock()
	if err != nil {
		slog.Error("获取进程锁失败", "err", err)
		fmt.Fprintf(os.Stderr, "错误：获取进程锁失败: %v\n", err)
		return 1
	}
	if !locked {
		slog.Error("无法获取进程锁，当前目录下已有进程控制器实例在运行")
		fmt.Fprintln(os.Stderr, "错误：当前目录下已有进程控制器实例在运行，请先关闭后再启动（清理操作同理）")
		return 1
	}
	var unlockOnce sync.Once
	unlock := func() {
		unlockOnce.Do(func() { _ = lock.Unlock() })
	}
	defer unlock()

	return start(configFile, daemonMode, dir, unlock)
}

// ControllerRuntime 控制器运行期资源与优雅关闭逻辑。
type ControllerRuntime struct {
	controller *process.Controller
	sw         *StatusWriter
	rpcMu      sync.Mutex
	rpcServer  *localrpc.Server
	shutdownCh chan string

	startOnce    sync.Once
	startBegan   chan struct{}
	startDone    chan struct{}
	startCtx     context.Context
	cancelStart  context.CancelFunc
	shutdownOnce sync.Once

	// reportStopCh 用于停止状态报告协程
	reportStopCh chan struct{}
}

// NewControllerRuntime 加载配置并初始化 Controller、状态文件与遗留进程清理器。
func NewControllerRuntime(configFile, dir string) (*ControllerRuntime, error) {
	cfg, err := LoadConfig(configFile)
	if err != nil {
		return nil, err
	}

	registry := process.NewPidRegistry(filepath.Join(dir, PidRegistryFileName))
	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupSpecs(cfg.Specs)
	controller, err := process.NewController(cfg.Specs, registry)
	if err != nil {
		return nil, err
	}
	startCtx, cancelStart := context.WithCancel(context.Background())
	sw := NewStatusWriter(controller, filepath.Join(dir, StatusFileName), configFile)
	sw.Start()

	rt := &ControllerRuntime{
		controller:   controller,
		sw:           sw,
		startBegan:   make(chan struct{}),
		startDone:    make(chan struct{}),
		startCtx:     startCtx,
		cancelStart:  cancelStart,
		reportStopCh: make(chan struct{}),
		shutdownCh:   make(chan string, 2),
	}
	return rt, nil
}

// StartProcesses 启动全部受管进程并进入运行阶段（幂等）。
func (rt *ControllerRuntime) StartProcesses() {
	rt.startOnce.Do(func() {
		close(rt.startBegan)
		defer close(rt.startDone)
		snapshots := rt.controller.Snapshots()
		enabled := 0
		for _, snapshot := range snapshots {
			if snapshot.Enabled {
				enabled++
			}
		}
		slog.Info("开始启动受管进程", "configured", len(snapshots), "enabled", enabled)
		results := rt.controller.StartAll(rt.startCtx)
		failed := 0
		for _, result := range results {
			if result.Err != nil {
				failed++
				slog.Error("启动进程失败", "name", result.Name, "err", result.Err)
			}
		}
		if rt.startCtx.Err() != nil || rt.controller.IsShuttingDown() {
			return
		}
		rt.sw.SetState("RUNNING")
		slog.Info("进程启动编排完成", "total", len(results), "succeeded", len(results)-failed, "failed", failed)
		go func() {
			defer recoverPanic("状态报告")
			reportStatusLoop(rt.controller, rt.reportStopCh)
		}()
	})
}

// DoShutdown 执行优雅关闭（信号、RPC 与服务停止共用，保证只执行一次）。
func (rt *ControllerRuntime) DoShutdown() {
	rt.shutdownOnce.Do(func() {
		rt.controller.BeginShutdown()
		rt.cancelStart()
		select {
		case <-rt.startBegan:
			select {
			case <-rt.startDone:
			case <-time.After(5 * time.Second):
				slog.Warn("启动编排取消响应超时，关闭流程将继续等待 Controller 串行化")
			}
		default:
		}
		close(rt.reportStopCh)
		rt.sw.SetState("STOPPING")
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		// RPC 停止使用独立短超时：活跃 RPC 请求（如 start 等待依赖就绪）可能
		// 长时间占用 handler goroutine，若共用主预算会耗尽进程停止时间。
		rpcCtx, rpcCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := rt.stopRPC(rpcCtx); err != nil {
			slog.Warn("停止本机 RPC 服务失败", "err", err)
		}
		rpcCancel()
		for _, result := range rt.controller.Shutdown(ctx) {
			if result.Err != nil {
				slog.Error("关闭进程失败", "name", result.Name, "err", result.Err)
			}
		}
		rt.sw.WriteFinal()
		CloseLogWriter()
	})
}

// start 组装信号处理、本机 RPC 与交互式 Shell 的运行流程。
func start(configFile string, daemonMode bool, dir string, unlock func()) int {
	defer recoverPanic("控制器主流程")

	rt, err := NewControllerRuntime(configFile, dir)
	if err != nil {
		slog.Error("启动进程控制器失败", "err", err)
		fmt.Fprintf(os.Stderr, "错误：启动进程控制器失败: %v\n", err)
		return 1
	}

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
			rt.RequestShutdown("信号")
			return
		}
		rt.DoShutdown()
		if unlock != nil {
			unlock()
		}
		os.Exit(0)
	}()

	if daemonMode {
		if err := rt.StartRPC(dir); err != nil {
			slog.Error("启动本机 RPC 服务失败", "err", err)
			rt.DoShutdown()
			return 1
		}
	}

	rt.StartProcesses()

	if daemonMode {
		slog.Info("进程控制器已在守护进程模式下启动")
		reason := <-rt.ShutdownRequests()
		slog.Info(fmt.Sprintf("开始优雅关闭（触发: %s）", reason))
		rt.DoShutdown()
		return 0
	}

	shell := cli.NewShell(rt.controller)
	shell.Run()
	rt.DoShutdown()
	return 0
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
func reportStatusLoop(controller *process.Controller, stopCh <-chan struct{}) {
	select {
	case <-stopCh:
		return
	case <-time.After(60 * time.Second):
	}
	reportStatus(controller)
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			reportStatus(controller)
		}
	}
}

func reportStatus(controller *process.Controller) {
	total, running, failed := 0, 0, 0
	var runningNames, failedNames []string
	for _, snapshot := range controller.Snapshots() {
		if !snapshot.Enabled {
			continue
		}
		total++
		switch snapshot.Phase {
		case process.PhaseRunning:
			running++
			runningNames = append(runningNames, snapshot.Name)
		case process.PhaseFailed, process.PhaseStopFailed:
			failed++
			failedNames = append(failedNames, snapshot.Name)
		}
	}
	slog.Info(fmt.Sprintf("状态报告 - 总进程数: %d, 运行中: %d, [%s], 失败: %d, [%s]",
		total, running, strings.Join(runningNames, ", "), failed, strings.Join(failedNames, ", ")))
}

// DataDir 返回数据目录（用于锁文件、PID 注册表、状态文件与本机 RPC 端点）。
// 目录由环境变量 DATA_DIR 指定，默认为 data。
func DataDir() string {
	if v := os.Getenv("DATA_DIR"); v != "" {
		return v
	}
	return "data"
}
