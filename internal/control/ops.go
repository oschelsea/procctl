package control

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/platform"
	"procctl/model"
	"procctl/process"
)

const (
	startWaitTimeout = 60 * time.Second
	stopWaitTimeout  = 120 * time.Second
)

func printStatusTable(st *localrpc.StatusPayload) {
	fmt.Printf("控制器: PID %d, 阶段: %s, 更新时间: %s, schema=%d\n",
		st.ControllerPID, st.State, st.UpdatedAt.Format(time.RFC3339), st.SchemaVersion)
	fmt.Printf("配置文件: %s\n", st.ConfigFile)
	for _, snapshot := range st.Processes {
		fmt.Printf("  %-24s %-18s desired=%-4s health=%-10s pid=%-8d generation=%-4d restarts=%-4d",
			snapshot.Name, snapshot.Phase, snapshot.DesiredState, snapshot.Health,
			snapshot.PID, snapshot.Generation, snapshot.RestartCount)
		if snapshot.LastError != "" {
			fmt.Printf(" error=%q", snapshot.LastError)
		}
		fmt.Println()
	}
}

func rpcCall(dir, method, name string, timeout time.Duration) (localrpc.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return localrpc.Call(ctx, dir, localrpc.Request{Method: method, Name: name})
}

func RunStartOperation(configFile, dir string) int {
	if response, err := rpcCall(dir, "status", "", 2*time.Second); err == nil && response.OK && response.Status != nil {
		fmt.Println("控制器已在运行")
		printStatusTable(response.Status)
		return 0
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}
	cmd := platform.NewDetachedCommand(self, configFile, "--daemon")
	// 置 nil 由 os/exec 直接绑定 OS 的空设备，避免 Unix 下父进程退出关闭管道导致子进程触发 SIGPIPE
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：启动控制器失败:", err)
		return 1
	}
	daemonPID := cmd.Process.Pid
	// 异步回收子进程并实时感知早退，防止 Unix 上僵尸进程仍被 IsPidAlive 判定为存活
	exitCh := make(chan error, 1)
	go func() {
		exitCh <- cmd.Wait()
	}()
	fmt.Printf("正在启动进程控制器（PID: %d）...\n", daemonPID)
	slog.Info("已启动后台控制器，正在等待受管进程就绪", "controllerPid", daemonPID, "configFile", configFile)
	deadline := time.Now().Add(startWaitTimeout)
	var last *localrpc.StatusPayload
	progress := newStartProgressReporter()
	for time.Now().Before(deadline) {
		select {
		case <-exitCh:
			fmt.Fprintln(os.Stderr, "错误：控制器进程已退出，请查看日志")
			return 1
		default:
		}
		if !model.IsPidAlive(daemonPID) {
			fmt.Fprintln(os.Stderr, "错误：控制器进程已退出，请查看日志")
			return 1
		}
		response, err := rpcCall(dir, "status", "", time.Second)
		if err == nil && response.OK && response.Status != nil {
			last = response.Status
			progress.Report(last)
			if last.State != "STARTING" {
				fmt.Println("进程控制器已启动")
				printStatusTable(last)
				return 0
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	if last != nil {
		fmt.Println("控制器已启动，部分进程仍在等待依赖或健康检查")
		printStatusTable(last)
		return 0
	}
	fmt.Fprintln(os.Stderr, "错误：等待控制器 RPC 就绪超时")
	return 1
}

type startProgressReporter struct {
	connected bool
	states    map[string]string
}

func newStartProgressReporter() *startProgressReporter {
	return &startProgressReporter{states: make(map[string]string)}
}

// Report 只输出状态发生变化的进程，避免 RPC 轮询和健康检查产生重复日志。
func (r *startProgressReporter) Report(st *localrpc.StatusPayload) {
	if !r.connected {
		r.connected = true
		enabled := 0
		for _, snapshot := range st.Processes {
			if snapshot.Enabled {
				enabled++
			}
		}
		slog.Info("已连接进程控制器", "controllerPid", st.ControllerPID, "configured", len(st.Processes), "enabled", enabled)
	}
	changed := false
	ready := 0
	failed := 0
	total := 0
	for _, snapshot := range st.Processes {
		if !snapshot.Enabled {
			continue
		}
		total++
		if snapshot.Ready() {
			ready++
		}
		if snapshot.Phase == process.PhaseFailed || snapshot.Phase == process.PhaseStopFailed {
			failed++
		}
		signature := fmt.Sprintf("%s|%s|%s|%d|%d|%d|%s", snapshot.Phase, snapshot.Health, snapshot.DesiredState, snapshot.PID, snapshot.Generation, snapshot.RestartCount, snapshot.LastError)
		if r.states[snapshot.Name] == signature {
			continue
		}
		r.states[snapshot.Name] = signature
		changed = true
		logStartProcessState(snapshot)
	}
	if changed {
		slog.Info("启动进度", "ready", ready, "total", total, "pending", total-ready-failed, "failed", failed)
	}
}

func logStartProcessState(snapshot process.ProcessSnapshot) {
	attrs := []any{
		"name", snapshot.Name,
		"displayName", snapshot.DisplayName,
		"phase", snapshot.Phase,
		"health", snapshot.Health,
		"pid", snapshot.PID,
		"restarts", snapshot.RestartCount,
	}
	if snapshot.LastError != "" {
		attrs = append(attrs, "err", snapshot.LastError)
	}
	switch snapshot.Phase {
	case process.PhaseStopped:
		slog.Info("进程等待启动调度", attrs...)
	case process.PhaseWaitingDependency:
		slog.Info("进程正在等待依赖", attrs...)
	case process.PhaseStarting:
		slog.Info("进程正在启动", attrs...)
	case process.PhaseRunning:
		if snapshot.Ready() {
			slog.Info("进程已就绪", attrs...)
		} else {
			slog.Info("进程已运行，等待健康检查", attrs...)
		}
	case process.PhaseBackoff:
		slog.Warn("进程启动失败，等待自动重试", attrs...)
	case process.PhaseFailed, process.PhaseStopFailed:
		slog.Error("进程启动失败", attrs...)
	case process.PhaseStopping:
		slog.Info("进程正在停止", attrs...)
	default:
		slog.Info("进程状态更新", attrs...)
	}
}

func RunStopOperation(configFile, dir string, force bool) int {
	statusResponse, statusErr := rpcCall(dir, "status", "", 2*time.Second)
	if statusErr != nil || !statusResponse.OK || statusResponse.Status == nil {
		fmt.Println("控制器未运行，清理可能残留的进程...")
		return runCleanupLocked(configFile, dir)
	}
	pid := statusResponse.Status.ControllerPID
	response, err := rpcCall(dir, "shutdown", "", 5*time.Second)
	shutdownRequested := err == nil && response.OK
	if !shutdownRequested {
		if !force {
			if err != nil {
				fmt.Fprintln(os.Stderr, "错误：请求关闭失败:", err)
			} else {
				fmt.Fprintln(os.Stderr, "错误：请求关闭失败:", response.Error)
			}
			return 1
		}
		fmt.Fprintln(os.Stderr, "关闭请求失败，改为强制终止")
	} else {
		deadline := time.Now().Add(stopWaitTimeout)
		for time.Now().Before(deadline) {
			if !model.IsPidAlive(pid) {
				fmt.Println("控制器及受管进程已停止")
				return 0
			}
			time.Sleep(500 * time.Millisecond)
		}
		if !force {
			fmt.Fprintln(os.Stderr, "错误：等待控制器退出超时，可使用 --force")
			return 1
		}
	}
	if !sameExecutable(pid) {
		fmt.Fprintln(os.Stderr, "错误：控制器 PID 身份校验失败，拒绝强制终止")
		return 1
	}
	if target, err := os.FindProcess(pid); err == nil {
		_ = target.Kill()
	}
	for deadline := time.Now().Add(5 * time.Second); model.IsPidAlive(pid) && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	return runCleanupLocked(configFile, dir)
}

func RunStatusOperation(dir string) int {
	response, err := rpcCall(dir, "status", "", 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, "进程控制器未运行或 RPC 不可用:", err)
		if legacy := app.ReadControllerStatus(dir); legacy != nil {
			fmt.Printf("最后监控快照: state=%s updatedAt=%s\n", legacy.State, legacy.UpdatedAt.Format(time.RFC3339))
		}
		return 1
	}
	if !response.OK || response.Status == nil {
		fmt.Fprintln(os.Stderr, "状态查询失败:", response.Error)
		return 1
	}
	printStatusTable(response.Status)
	return 0
}

func RunRestartOperation(configFile, dir string, force bool) int {
	if code := RunStopOperation(configFile, dir, force); code != 0 {
		return code
	}
	return RunStartOperation(configFile, dir)
}

func runCleanupLocked(configFile, dir string) int {
	lock := flock.New(filepath.Join(dir, app.LockFileName))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		fmt.Fprintln(os.Stderr, "错误：控制器仍在运行或无法获取实例锁")
		return 1
	}
	defer func() { _ = lock.Unlock() }()
	cfg, err := app.LoadConfig(configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：加载配置失败，无法清理:", err)
		return 1
	}
	registry := process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName))
	process.NewProcessCleaner(registry).CleanupSpecs(cfg.Specs)
	return 0
}

func sameExecutable(pid int) bool {
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	target, err := proc.Exe()
	if err != nil {
		return false
	}
	self, err := os.Executable()
	if err != nil {
		return false
	}
	targetAbs, _ := filepath.Abs(target)
	selfAbs, _ := filepath.Abs(self)
	if resolved, err := filepath.EvalSymlinks(targetAbs); err == nil {
		targetAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(selfAbs); err == nil {
		selfAbs = resolved
	}
	targetClean := filepath.Clean(targetAbs)
	selfClean := filepath.Clean(selfAbs)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(targetClean, selfClean)
	}
	return targetClean == selfClean
}
