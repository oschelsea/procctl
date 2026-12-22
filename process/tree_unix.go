//go:build !windows

package process

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"syscall"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"
)

// setupSysProcAttr 将子进程设置为新进程组的组长，
// 以便后续通过进程组信号一次性终止整个进程树。
func setupSysProcAttr(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminateProcessTree 向 pid 领导的进程组发信号终止整棵进程树
// （本控制器启动的进程均以 Setpgid 成为进程组组长）。
// 先 SIGTERM 优雅终止，在 grace 内等待整个进程组退出；grace 用尽或 ctx 取消后仍有存活进程则 SIGKILL 强杀。
func terminateProcessTree(ctx context.Context, pid int, grace time.Duration) {
	if pid <= 0 {
		return
	}
	slog.Info(fmt.Sprintf("准备终止进程组 pid=%d，优雅等待上限 %s", pid, grace))

	_ = syscall.Kill(-pid, syscall.SIGTERM)

	if waitTreeGone(ctx, func() bool { return isProcessGroupAlive(pid) }, grace) {
		return
	}
	slog.Warn(fmt.Sprintf("强制终止进程组: pid=%d", pid))
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

// isProcessGroupAlive 检查以 pid 为组长的进程组中是否仍有进程存活。
func isProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	// 向 -pid 发送信号 0：若进程组中仍有至少一个存活进程，返回 nil 或 EPERM；若进程组已全部退出则返回 ESRCH
	err := syscall.Kill(-pid, 0)
	return err == nil || err == syscall.EPERM
}

// collectLeftoverMembers 返回主进程 leaderPID 退出后仍留在其进程组中的进程。
//
// 本控制器启动的实例都是进程组组长，子孙进程默认留在同一个进程组里。
// 只接受不早于主进程创建的成员；无法确定主进程创建时间时不做采集。
func collectLeftoverMembers(leaderPID int, leaderCreateTime int64) []treeMember {
	if leaderPID <= 0 || leaderCreateTime <= 0 || !isProcessGroupAlive(leaderPID) {
		return nil
	}
	pids, err := gopsprocess.Pids()
	if err != nil {
		return nil
	}
	var members []treeMember
	for _, candidate := range pids {
		pid := int(candidate)
		if pid == leaderPID {
			continue
		}
		pgid, err := syscall.Getpgid(pid)
		if err != nil || pgid != leaderPID {
			continue
		}
		member := newTreeMember(pid)
		if member.createTime == 0 || member.createTime+createTimeSlack() < leaderCreateTime {
			continue
		}
		members = append(members, member)
	}
	return members
}

// terminateLeftoverTree 终止残留成员所在的进程组。
// 调用方已确认至少有一个采集时的成员仍然存活：进程组非空期间其组 ID 不会被系统复用，按组发信号是安全的。
func terminateLeftoverTree(ctx context.Context, leaderPID int, _ []treeMember, grace time.Duration) {
	terminateProcessTree(ctx, leaderPID, grace)
}

// killProcessGracefully 向进程发送 SIGTERM 信号。
func killProcessGracefully(pid int) bool {
	return syscall.Kill(pid, syscall.SIGTERM) == nil
}

// forceKillProcess 向进程发送 SIGKILL 信号。
func forceKillProcess(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
