//go:build !windows

package process

import (
	"fmt"
	"log/slog"
	"os/exec"
	"syscall"
	"time"

	"procctl/model"
)

// setupSysProcAttr 将子进程设置为新进程组的组长，
// 以便后续通过进程组信号一次性终止整个进程树。
func setupSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessTree 终止进程树（先 SIGTERM 优雅终止，超时后 SIGKILL 强杀）。
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	killProcessTreeByPid(cmd.Process.Pid)
}

// killProcessTreeByPid 向 pid 领导的进程组发信号终止整棵进程树
// （本控制器启动的进程均以 Setpgid 成为进程组组长）。
// 先 SIGTERM 优雅终止，超时后 SIGKILL 强杀。
func killProcessTreeByPid(pid int) {
	if pid <= 0 {
		return
	}
	slog.Info(fmt.Sprintf("准备终止进程组 pid=%d", pid))

	_ = syscall.Kill(-pid, syscall.SIGTERM)

	deadline := time.Now().Add(2 * time.Second)
	for model.IsPidAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}

	if model.IsPidAlive(pid) {
		slog.Warn(fmt.Sprintf("强制终止进程组: pid=%d", pid))
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// findTargetChildProcess 在 Unix 上不可见控制台模式，返回 0。
func findTargetChildProcess(pid int) int {
	return 0
}

// killProcessGracefully 向进程发送 SIGTERM 信号。
func killProcessGracefully(pid int) bool {
	return syscall.Kill(pid, syscall.SIGTERM) == nil
}

// forceKillProcess 向进程发送 SIGKILL 信号。
func forceKillProcess(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
