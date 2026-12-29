//go:build !windows

package process

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/model"
)

// setupSysProcAttr 将子进程设置为新进程组的组长，
// 以便后续通过进程组信号一次性终止整个进程树。
func setupSysProcAttr(cmd *exec.Cmd, _ bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// terminateProcessTree 向 root 所在的进程组发信号终止整棵进程树
// （本控制器启动的进程均以 Setpgid 成为进程组组长，子孙进程默认留在同一个组里）。
// 先 SIGTERM 优雅终止，在 grace 内等待整个进程组退出；grace 用尽或 ctx 取消后仍有存活进程则 SIGKILL 强杀。
func terminateProcessTree(ctx context.Context, root treeMember, grace time.Duration) {
	target := signalTarget(root)
	if target == 0 {
		return
	}
	slog.Info(fmt.Sprintf("准备终止进程组 pid=%d，信号目标 %d，优雅等待上限 %s", root.pid, target, grace))

	_ = syscall.Kill(target, syscall.SIGTERM)

	if waitTreeGone(ctx, func() bool { return targetAlive(target) }, grace) {
		return
	}
	slog.Warn(fmt.Sprintf("强制终止进程组: pid=%d，信号目标 %d", root.pid, target))
	_ = syscall.Kill(target, syscall.SIGKILL)
}

// signalTarget 返回终止以 root 为根的进程树时 kill 的目标：负数表示进程组，正数表示单个进程，
// 0 表示已经没有需要终止的进程。
//
// 实例的主进程就是进程组组长。上次运行登记的残留子进程（见 PidRecord.Leftovers）则不是：
// 它们仍留在已退出的主进程的组里，向 -pid 发信号只会得到 ESRCH，必须先查出所在的组。
func signalTarget(root treeMember) int {
	if root.pid <= 0 {
		return 0
	}
	if root.createTime != 0 {
		// 该 PID 已属于另一个进程：进程组非空期间其组 ID 不会被复用，说明原来的组已全部退出。
		if current := currentCreateTime(root.pid, root.createTime); current != 0 && !sameCreateTime(root.createTime, current) {
			return 0
		}
	}
	if isProcessGroupAlive(root.pid) {
		return -root.pid
	}
	group, err := syscall.Getpgid(root.pid)
	if err != nil {
		return 0
	}
	// 与控制器同组时不能按组发信号，否则会终止控制器自己。
	if group <= 1 || group == syscall.Getpgrp() {
		return root.pid
	}
	return -group
}

// isProcessGroupAlive 检查以 pid 为组长的进程组中是否仍有进程存活。
func isProcessGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return signalable(-pid)
}

// signalable 检查 kill 的目标是否仍存在。target 为负数时表示进程组。
func signalable(target int) bool {
	// 发送信号 0：目标（进程组中至少一个成员）存在时返回 nil 或 EPERM，全部退出后返回 ESRCH
	err := syscall.Kill(target, 0)
	return err == nil || err == syscall.EPERM
}

// targetAlive 检查 kill 的目标中是否还有仍在运行的进程。只剩僵尸进程时也算全部退出：
// 它们能接收信号却不会再消失，等下去只会白白用完优雅停止的时长，见 model.IsZombie。
func targetAlive(target int) bool {
	if !signalable(target) {
		return false
	}
	if target > 0 {
		return !model.IsZombie(target)
	}
	return !onlyZombies(-target)
}

// onlyZombies 判断进程组中是否只剩僵尸进程。枚举不到任何成员时返回 false，按仍有进程在运行处理。
func onlyZombies(group int) bool {
	if runtime.GOOS != "linux" || model.IsPidAlive(group) {
		return false
	}
	pids, err := gopsprocess.Pids()
	if err != nil {
		return false
	}
	found := false
	for _, candidate := range pids {
		pid := int(candidate)
		if pgid, err := syscall.Getpgid(pid); err != nil || pgid != group {
			continue
		}
		if !model.IsZombie(pid) {
			return false
		}
		found = true
	}
	return found
}

// collectLeftoverMembers 返回主进程 leaderPID 退出后仍留在其进程组中的进程。
//
// 本控制器启动的实例都是进程组组长，子孙进程默认留在同一个进程组里。
// 只接受不早于主进程创建的成员；无法确定主进程创建时间时不做采集。
func collectLeftoverMembers(leaderPID int, leaderCreateTime int64) []treeMember {
	if leaderPID <= 0 || leaderCreateTime <= 0 || !isProcessGroupAlive(leaderPID) {
		return nil
	}
	// 进程组非空期间其组 ID 不会被复用；该 PID 上已是另一个进程，说明原来的组早已全部退出。
	if current := currentCreateTime(leaderPID, leaderCreateTime); current != 0 && !sameCreateTime(leaderCreateTime, current) {
		return nil
	}
	slack := createTimeSlack()
	if isBootIdentity(leaderCreateTime) {
		slack = 0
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
		if err != nil || pgid != leaderPID || model.IsZombie(pid) {
			continue
		}
		member := newTreeMember(pid)
		if member.createTime == 0 || member.createTime+slack < leaderCreateTime {
			continue
		}
		members = append(members, member)
	}
	return members
}

// terminateLeftoverTree 终止残留成员所在的进程组。
// 调用方已确认至少有一个采集时的成员仍然存活：进程组非空期间其组 ID 不会被系统复用，按组发信号是安全的。
func terminateLeftoverTree(ctx context.Context, leaderPID int, _ []treeMember, grace time.Duration) {
	terminateProcessTree(ctx, treeMember{pid: leaderPID}, grace)
}

// collectNewLeftovers 返回残留进程登记之后又拉起的进程：它们同样留在主进程的进程组里。
func collectNewLeftovers(leaderPID int, leaderCreateTime int64, _ []treeMember) []treeMember {
	return collectLeftoverMembers(leaderPID, leaderCreateTime)
}

// forceKillTree 立即强制终止以 pid 为组长的进程组。
func forceKillTree(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

// killProcessGracefully 向进程发送 SIGTERM 信号。
func killProcessGracefully(pid int) bool {
	return syscall.Kill(pid, syscall.SIGTERM) == nil
}

// forceKillProcess 向进程发送 SIGKILL 信号。
func forceKillProcess(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
