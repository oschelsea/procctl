// Package control 实现外部运维操作（start/stop/status/restart）：
// 通过状态文件与控制文件与运行中的控制器实例协作，控制器未运行时执行幂等清理。
package control

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"

	"procctl/internal/app"
	"procctl/internal/platform"
	"procctl/model"
	"procctl/process"
)

const (
	// startWaitTimeout 启动操作等待控制器就绪的超时；stopWaitTimeout 停止操作等待控制器退出的超时。
	startWaitTimeout = 60 * time.Second
	stopWaitTimeout  = 120 * time.Second
)

// writeControlCommand 原子写入控制命令（临时文件 + 重命名，避免读到半截内容）。
func writeControlCommand(dir, command string) error {
	target := filepath.Join(dir, app.ControlFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(command+"\n"), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// printStatusTable 以易读格式输出状态快照。
func printStatusTable(st *app.ControllerStatus) {
	fmt.Printf("控制器: PID %d, 阶段: %s, 状态更新时间: %s\n",
		st.ControllerPid, st.State, st.UpdatedAt.Format("2006-01-02 15:04:05"))
	fmt.Printf("配置文件: %s\n", st.ConfigFile)
	fmt.Println("进程列表:")
	for _, e := range st.Processes {
		fmt.Printf("  %-24s %-10s pid=%-8d 重启次数=%-4d 启动时间=%s\n",
			e.Name, e.Status, e.Pid, e.RestartCount, orDash(e.StartTime))
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// RunStartOperation 以后台守护进程方式启动控制器，并等待其就绪。
func RunStartOperation(configFile, dir string) int {
	if st := app.ReadControllerStatus(dir); st.IsFresh() && model.IsPidAlive(st.ControllerPid) {
		fmt.Printf("控制器已在运行（PID: %d），无需重复启动\n", st.ControllerPid)
		printStatusTable(st)
		return 0
	}

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}

	// 守护进程以脱离终端方式运行，stdout/stderr 直接丢弃：
	// 日志已由 slog 同时写入控制台（前台模式）与滚动文件 logs/procctl.log，
	// 主流程 panic 由 recoverPanic 兜底记入日志，不再需要额外的控制台日志文件。
	logDir := os.Getenv("loggingDir")
	if logDir == "" {
		logDir = "logs"
	}

	cmd := platform.NewDetachedCommand(self, configFile, "--daemon")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：启动控制器失败:", err)
		return 1
	}
	daemonPid := cmd.Process.Pid
	fmt.Printf("正在启动进程控制器（PID: %d），等待就绪...\n", daemonPid)

	deadline := time.Now().Add(startWaitTimeout)
	for time.Now().Before(deadline) {
		if !model.IsPidAlive(daemonPid) {
			fmt.Fprintf(os.Stderr, "错误：控制器进程已退出（配置错误或端口冲突等），请查看日志: %s\n",
				filepath.Join(logDir, "procctl.log"))
			return 1
		}
		if st := app.ReadControllerStatus(dir); st.IsFresh() && st.ControllerPid == daemonPid && st.State != "STARTING" {
			fmt.Println("进程控制器已启动")
			printStatusTable(st)
			return 0
		}
		time.Sleep(500 * time.Millisecond)
	}
	// 控制器已在运行但进程仍在启动中（如等待依赖健康检查），不视为失败
	if st := app.ReadControllerStatus(dir); st.IsFresh() && model.IsPidAlive(daemonPid) {
		fmt.Println("进程控制器已启动，进程仍在启动中（如等待依赖的健康检查），可稍后用 status 查看")
		printStatusTable(st)
		return 0
	}
	fmt.Fprintln(os.Stderr, "错误：等待控制器就绪超时，请查看日志: "+filepath.Join(logDir, "procctl.log"))
	return 1
}

// RunStopOperation 请求守护进程优雅退出并等待；超时后可用 --force 强制结束。
func RunStopOperation(configFile, dir string, force bool) int {
	st := app.ReadControllerStatus(dir)
	if !st.IsFresh() || !model.IsPidAlive(st.ControllerPid) {
		// 控制器不在运行：直接清理可能残留的孤儿进程，
		// 保证 stop 执行完后“没有任何受管进程在跑”（幂等终态）
		fmt.Println("进程控制器未在运行，清理可能残留的进程...")
		return runCleanupLocked(configFile, dir)
	}

	fmt.Printf("正在请求进程控制器优雅关闭（PID: %d），等待所有进程停止...\n", st.ControllerPid)
	if err := writeControlCommand(dir, "shutdown"); err != nil {
		fmt.Fprintln(os.Stderr, "错误：写入控制命令失败:", err)
		return 1
	}

	controllerPid := st.ControllerPid
	deadline := time.Now().Add(stopWaitTimeout)
	for time.Now().Before(deadline) {
		if !model.IsPidAlive(controllerPid) {
			fmt.Println("进程控制器已退出，所有受管进程已停止")
			return 0
		}
		time.Sleep(500 * time.Millisecond)
	}

	if !force {
		fmt.Fprintln(os.Stderr, "错误：等待控制器退出超时，可用 stop --force 强制结束并清理")
		return 1
	}

	slog.Warn("等待控制器退出超时，强制结束控制器进程", "pid", controllerPid)
	if p, err := os.FindProcess(controllerPid); err == nil {
		_ = p.Kill()
	}
	forceDeadline := time.Now().Add(5 * time.Second)
	for model.IsPidAlive(controllerPid) && time.Now().Before(forceDeadline) {
		time.Sleep(100 * time.Millisecond)
	}

	// 强制结束后兜底清理可能残留的受管进程
	fmt.Println("执行兜底清理检查...")
	return runCleanupLocked(configFile, dir)
}

// RunStatusOperation 输出当前状态快照。
func RunStatusOperation(dir string) int {
	st := app.ReadControllerStatus(dir)
	if st == nil {
		fmt.Println("进程控制器未运行（无状态文件）")
		return 1
	}
	printStatusTable(st)
	if !st.IsFresh() || !model.IsPidAlive(st.ControllerPid) {
		fmt.Println("注意：状态信息已过期，控制器可能未在运行")
	}
	return 0
}

// RunRestartOperation 先停止再启动控制器。
func RunRestartOperation(configFile, dir string, force bool) int {
	if code := RunStopOperation(configFile, dir, force); code != 0 {
		return code
	}
	return RunStartOperation(configFile, dir)
}

// runCleanupLocked 持有实例锁执行独立清理。
// 与控制器共用同一把锁：控制器存活时拒绝清理，防止误杀正在管理的进程。
func runCleanupLocked(configFile, dir string) int {
	lock := flock.New(filepath.Join(dir, app.LockFileName))
	locked, err := lock.TryLock()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：获取进程锁失败:", err)
		return 1
	}
	if !locked {
		fmt.Fprintln(os.Stderr, "进程控制器正在运行，拒绝执行清理（请先 stop）")
		return 1
	}
	defer func() { _ = lock.Unlock() }()

	cfg, err := app.LoadConfig(configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：加载配置失败，无法清理:", err)
		return 1
	}

	registry := process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName))
	pm := process.NewProcessManager()
	pm.SetPidRegistry(registry)
	pm.Initialize(cfg.Processes)

	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupOrphanedProcesses(pm)
	return 0
}
