//go:build windows

package process

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"
)

const (
	// detachedProcess 即 Windows DETACHED_PROCESS 创建标志。可见窗口由
	// cmd 的 start 命令创建，外层包装进程不应再创建一个空窗口。
	detachedProcess = 0x00000008
	// createNoWindow 即 Windows CREATE_NO_WINDOW 创建标志。
	createNoWindow = 0x08000000
)

// setupSysProcAttr 根据配置决定是否为控制台程序创建独立的可见窗口。
// 不可见模式显式禁用窗口，避免 Windows Terminal 创建额外标签页。
func setupSysProcAttr(cmd *exec.Cmd, visibleConsole bool) {
	if visibleConsole {
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess}
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow, HideWindow: true}
}

// terminateProcessTree 终止以 pid 为根的进程树：先请求优雅关闭，在 grace 内等待进程树退出；
// grace 用尽或 ctx 取消后仍有存活进程则强制终止。
// 进程树中没有任何进程能接收关闭请求时（常见于控制台程序）不做无意义的等待，直接强制终止。
func terminateProcessTree(ctx context.Context, pid int, grace time.Duration) {
	if pid <= 0 {
		return
	}

	root := newTreeMember(pid)
	descendantPids := collectDescendants(pid)
	descendants := make([]treeMember, 0, len(descendantPids))
	for _, descendantPid := range descendantPids {
		descendants = append(descendants, newTreeMember(descendantPid))
	}
	treeAlive := func() bool {
		if root.alive() {
			return true
		}
		for _, member := range descendants {
			if member.alive() {
				return true
			}
		}
		return false
	}
	slog.Info(fmt.Sprintf("准备终止进程树 pid=%d，共 %d 个进程", pid, len(descendants)+1))

	// 第一步：优雅终止
	if requestTreeClose(pid) {
		if waitTreeGone(ctx, treeAlive, grace) {
			slog.Debug(fmt.Sprintf("进程树已优雅退出，pid=%d", pid))
			return
		}
	} else if !treeAlive() {
		return
	}

	// 第二步：强制终止仍存活的进程
	slog.Warn(fmt.Sprintf("强制终止进程树: pid=%d", pid))
	if root.alive() {
		c := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T", "/F")
		hideHelperWindow(c)
		if out, err := c.CombinedOutput(); err != nil {
			slog.Error(fmt.Sprintf("强制终止进程树失败: pid=%d, 输出: %s", pid, strings.TrimSpace(string(out))), "err", err)
		}
	}

	// 防御性兜底：若根节点已先行退出（导致 taskkill /T 无法执行）或 taskkill 后仍有孤儿子孙进程残留，逐个强制终止
	for _, member := range descendants {
		if member.alive() {
			slog.Warn(fmt.Sprintf("强制终止残留子进程: pid=%d", member.pid))
			forceKillProcess(member.pid)
		}
	}
}

// requestTreeClose 请求进程树优雅关闭，返回是否至少有一个进程接受了请求。
// 不带 /F 的 taskkill /T 向各进程的顶层窗口发送 WM_CLOSE：成功项写到 stdout、失败项写到 stderr，
// 因此按 stdout 是否有内容判断，不依赖本地化的提示文案。
// 没有顶层窗口的进程（CREATE_NO_WINDOW 的控制台程序，以及新式控制台宿主下的控制台程序）
// 无法接收该请求，此时等待没有意义。
func requestTreeClose(pid int) bool {
	c := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T")
	hideHelperWindow(c)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	accepted := len(bytes.TrimSpace(stdout.Bytes())) > 0
	if !accepted {
		slog.Debug(fmt.Sprintf("进程树无法接收优雅关闭请求: pid=%d, err=%v, 输出: %s",
			pid, err, strings.TrimSpace(stderr.String())))
	}
	return accepted
}

// collectDescendants 一次性枚举进程快照并收集 pid 的所有子孙进程 PID（带环检测）。
func collectDescendants(pid int) []int {
	var result []int
	procs, err := process.Processes()
	if err != nil {
		return result
	}
	childrenByPPID := make(map[int][]int, len(procs))
	for _, proc := range procs {
		ppid, err := proc.Ppid()
		if err != nil {
			continue
		}
		childrenByPPID[int(ppid)] = append(childrenByPPID[int(ppid)], int(proc.Pid))
	}
	visited := map[int]bool{pid: true}
	queue := []int{pid}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, child := range childrenByPPID[curr] {
			if visited[child] {
				continue
			}
			visited[child] = true
			result = append(result, child)
			queue = append(queue, child)
		}
	}
	return result
}

// collectLeftoverMembers 返回主进程 leaderPID 退出后仍在运行的子孙进程。
//
// Windows 不会在父进程退出后改写子进程的父 PID，因此沿父 PID 仍能找到它们。但父 PID 可能已被
// 无关进程复用，所以要求每个成员都不早于其父进程创建；主进程自身的 PID 若已被复用，
// 则它名下只有早于复用时刻创建的子进程才属于原实例。无法确定主进程创建时间时不做采集。
func collectLeftoverMembers(leaderPID int, leaderCreateTime int64) []treeMember {
	if leaderPID <= 0 || leaderCreateTime <= 0 {
		return nil
	}
	procs, err := process.Processes()
	if err != nil {
		return nil
	}
	childrenByPPID := make(map[int][]int, len(procs))
	for _, proc := range procs {
		ppid, err := proc.Ppid()
		if err != nil {
			continue
		}
		childrenByPPID[int(ppid)] = append(childrenByPPID[int(ppid)], int(proc.Pid))
	}
	// 主进程的 PID 已被别的进程占用时，记下那个进程的创建时刻。
	var reusedAt int64
	if current := processCreateTime(leaderPID); current != 0 && current != leaderCreateTime {
		reusedAt = current
	}
	var members []treeMember
	visited := map[int]bool{leaderPID: true}
	queue := []treeMember{{pid: leaderPID, createTime: leaderCreateTime}}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, childPID := range childrenByPPID[parent.pid] {
			if visited[childPID] {
				continue
			}
			visited[childPID] = true
			child := newTreeMember(childPID)
			if child.createTime == 0 || child.createTime < parent.createTime {
				continue
			}
			if parent.pid == leaderPID && reusedAt != 0 && child.createTime >= reusedAt {
				continue
			}
			members = append(members, child)
			queue = append(queue, child)
		}
	}
	return members
}

// terminateLeftoverTree 逐个终止仍存活的残留成员及其子孙。主进程已不存在，无法再按整棵树一次终止。
func terminateLeftoverTree(ctx context.Context, _ int, members []treeMember, grace time.Duration) {
	for _, member := range members {
		if member.alive() {
			terminateProcessTree(ctx, member.pid, grace)
		}
	}
}

// killProcessGracefully 在 Windows 上无 SIGTERM 语义，返回 false 走强制关闭。
func killProcessGracefully(pid int) bool {
	return false
}

// forceKillProcess 使用 TerminateProcess 强制终止进程。
func forceKillProcess(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
