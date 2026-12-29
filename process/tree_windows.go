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

// terminateProcessTree 终止以 root 为根的进程树：先请求优雅关闭，在 grace 内等待进程树退出；
// grace 用尽或 ctx 取消后仍有存活进程则强制终止。
// 进程树中没有任何进程能接收关闭请求时（常见于控制台程序）不做无意义的等待，直接强制终止。
//
// taskkill /T 只按父 PID 找子进程，而 Windows 不会在父进程退出后改写子进程的父 PID：
// root 的 PID 若曾属于另一个已退出的进程，那个进程留下的子进程会被当成 root 的子进程一并终止。
// 因此先按创建时间确认成员（见 descendantsOf）；发现这类外来进程时不使用 /T，改为逐个指定 PID。
func terminateProcessTree(ctx context.Context, root treeMember, grace time.Duration) {
	if root.pid <= 0 {
		return
	}
	descendants, strangers := collectDescendants(root)
	members := append([]treeMember{root}, descendants...)
	slog.Info(fmt.Sprintf("准备终止进程树 pid=%d，共 %d 个进程", root.pid, len(members)))

	// 第一步：优雅终止
	treeAlive := func() bool { return len(aliveMembers(members)) > 0 }
	if !treeAlive() {
		return
	}
	// 正常情况下按整棵树请求：树中只要有进程无法接收（例如控制台宿主），taskkill 就不会通知它的父进程，
	// 也就不必为一个注定等不到的退出耗尽 grace。
	request := taskkill([]int{root.pid}, "/T")
	if strangers {
		request = taskkill(alivePids(members))
	}
	if root.alive() && requestClose(request) {
		if waitTreeGone(ctx, treeAlive, grace) {
			slog.Debug(fmt.Sprintf("进程树已优雅退出，pid=%d", root.pid))
			return
		}
	} else if !treeAlive() {
		return
	}

	// 第二步：强制终止仍存活的进程。等待期间可能又产生了新的子进程，重新采集一次；
	// 之前采集到的成员也作为起点，它们的父进程可能已经退出，从 root 出发找不到。
	descendants, _ = collectDescendants(members...)
	members = append(members, descendants...)
	pids := alivePids(members)
	if len(pids) == 0 {
		return
	}
	slog.Warn(fmt.Sprintf("强制终止进程树: pid=%d，仍存活 %v", root.pid, pids))
	if out, err := taskkill(pids, "/F").CombinedOutput(); err != nil {
		// 成员在此期间自行退出也会报错，是否真的失败以下面的存活检查为准。
		slog.Debug(fmt.Sprintf("taskkill 未能终止全部进程: pid=%d, 输出: %s", root.pid, strings.TrimSpace(string(out))), "err", err)
	}

	// 防御性兜底：taskkill 无法执行或仍有成员残留时，逐个强制终止
	for _, member := range aliveMembers(members) {
		slog.Warn(fmt.Sprintf("强制终止残留进程: pid=%d", member.pid))
		forceKillProcess(member.pid)
	}
}

func aliveMembers(members []treeMember) []treeMember {
	var alive []treeMember
	for _, member := range members {
		if member.alive() {
			alive = append(alive, member)
		}
	}
	return alive
}

func alivePids(members []treeMember) []int {
	var pids []int
	for _, member := range aliveMembers(members) {
		pids = append(pids, member.pid)
	}
	return pids
}

// taskkill 构造针对 pids 的 taskkill 命令；flags 不含 /T 时只对这些进程本身生效。
func taskkill(pids []int, flags ...string) *exec.Cmd {
	args := append([]string(nil), flags...)
	for _, pid := range pids {
		args = append(args, "/PID", strconv.Itoa(pid))
	}
	c := exec.Command("taskkill", args...)
	prepareHelperCommand(c)
	return c
}

// requestClose 执行请求优雅关闭的 taskkill 命令，返回是否至少有一个进程接受了请求。
// 不带 /F 的 taskkill 向各进程的顶层窗口发送 WM_CLOSE：成功项写到 stdout、失败项写到 stderr，
// 因此按 stdout 是否有内容判断，不依赖本地化的提示文案。
// 没有顶层窗口的进程（CREATE_NO_WINDOW 的控制台程序，以及新式控制台宿主下的控制台程序）
// 无法接收该请求，此时等待没有意义。
func requestClose(c *exec.Cmd) bool {
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()
	accepted := len(bytes.TrimSpace(stdout.Bytes())) > 0
	if !accepted {
		slog.Debug(fmt.Sprintf("进程树无法接收优雅关闭请求: %v, err=%v, 输出: %s",
			c.Args, err, strings.TrimSpace(stderr.String())))
	}
	return accepted
}

// collectDescendants 枚举一次系统进程，返回 roots 的全部子孙进程（不含 roots 自身）。
// roots 可以已经退出：Windows 不会改写子进程的父 PID，沿父 PID 仍能找到它们。
// strangers 见 descendantsOf。
func collectDescendants(roots ...treeMember) (members []treeMember, strangers bool) {
	procs, err := process.Processes()
	if err != nil {
		slog.Warn("枚举系统进程失败，无法确认子进程", "err", err)
		return nil, true
	}
	childrenByPPID := make(map[int][]int, len(procs))
	for _, proc := range procs {
		ppid, err := proc.Ppid()
		if err != nil {
			continue
		}
		childrenByPPID[int(ppid)] = append(childrenByPPID[int(ppid)], int(proc.Pid))
	}
	return descendantsOf(roots, childrenByPPID, processCreateTime)
}

// descendantsOf 沿父 PID 收集 roots 的子孙进程（带环检测）。
//
// 父 PID 可能已被无关进程复用，所以按创建时间确认父子关系：子进程不会早于其父进程创建；
// 某个 root 的 PID 若已被复用，则它名下只有早于复用时刻创建的子进程才属于原来的进程。
// 创建时间未知的 root 无法确认哪些进程是它的子孙，不做采集；读不到创建时间的子进程同样不采集。
//
// strangers 表示有进程的父 PID 指向这棵树、却未能确认属于它：此时不能再按父 PID 终止整棵树。
func descendantsOf(roots []treeMember, childrenByPPID map[int][]int, createTimeOf func(pid int) int64) (members []treeMember, strangers bool) {
	visited := make(map[int]bool, len(roots))
	reusedAt := map[int]int64{}
	var queue []treeMember
	for _, root := range roots {
		if root.pid <= 0 || visited[root.pid] {
			continue
		}
		visited[root.pid] = true
		if root.createTime <= 0 {
			strangers = strangers || len(childrenByPPID[root.pid]) > 0
			continue
		}
		if current := createTimeOf(root.pid); current != 0 && current != root.createTime {
			reusedAt[root.pid] = current
		}
		queue = append(queue, root)
	}
	for len(queue) > 0 {
		parent := queue[0]
		queue = queue[1:]
		for _, childPID := range childrenByPPID[parent.pid] {
			if visited[childPID] {
				continue
			}
			visited[childPID] = true
			child := treeMember{pid: childPID, createTime: createTimeOf(childPID)}
			reused, isReused := reusedAt[parent.pid]
			if child.createTime == 0 || child.createTime < parent.createTime || (isReused && child.createTime >= reused) {
				strangers = true
				continue
			}
			members = append(members, child)
			queue = append(queue, child)
		}
	}
	return members, strangers
}

// collectLeftoverMembers 返回主进程 leaderPID 退出后仍在运行的子孙进程。
// 无法确定主进程创建时间时不做采集。
func collectLeftoverMembers(leaderPID int, leaderCreateTime int64) []treeMember {
	if leaderPID <= 0 || leaderCreateTime <= 0 {
		return nil
	}
	members, _ := collectDescendants(treeMember{pid: leaderPID, createTime: leaderCreateTime})
	return members
}

// collectNewLeftovers 返回残留进程登记之后又拉起的进程：从全部登记成员（包括已经退出的）沿父 PID 查找。
func collectNewLeftovers(_ int, _ int64, members []treeMember) []treeMember {
	found, _ := collectDescendants(members...)
	return found
}

// forceKillTree 立即强制终止以 pid 为根的进程树。先采集再终止：根退出后不影响按父 PID 查找，但查找需要它的创建时间。
func forceKillTree(pid int) {
	root := newTreeMember(pid)
	descendants, _ := collectDescendants(root)
	for _, member := range aliveMembers(append([]treeMember{root}, descendants...)) {
		forceKillProcess(member.pid)
	}
}

// terminateLeftoverTree 逐个终止仍存活的残留成员及其子孙。主进程已不存在，无法再按整棵树一次终止。
func terminateLeftoverTree(ctx context.Context, _ int, members []treeMember, grace time.Duration) {
	for _, member := range members {
		if member.alive() {
			terminateProcessTree(ctx, member, grace)
		}
	}
}

// killProcessGracefully 请求单个进程关闭它的窗口，不涉及它的子进程。
// 返回 false 表示它无法接收该请求（没有窗口的控制台程序），应直接强制终止。
func killProcessGracefully(pid int) bool {
	return requestClose(taskkill([]int{pid}))
}

// forceKillProcess 使用 TerminateProcess 强制终止进程。
func forceKillProcess(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
