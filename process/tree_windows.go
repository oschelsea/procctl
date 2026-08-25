//go:build windows

package process

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/shirou/gopsutil/v4/process"

	"procctl/model"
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

// killProcessTree 先尝试优雅终止，超时后强制终止进程树。
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	killProcessTreeByPid(cmd.Process.Pid)
}

// killProcessTreeByPid 终止以 pid 为根的进程树（先尝试优雅终止，超时后强制终止）。
func killProcessTreeByPid(pid int) {
	if pid <= 0 {
		return
	}

	descendants := collectDescendants(pid)
	slog.Info(fmt.Sprintf("准备终止进程树 pid=%d，共 %d 个进程", pid, len(descendants)+1))

	// 第一步：优雅终止（无 /F 的 taskkill /T 发送 WM_CLOSE，对控制台程序通常无效）
	c := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T")
	if out, err := c.CombinedOutput(); err != nil {
		slog.Debug(fmt.Sprintf("taskkill 优雅终止未生效: pid=%d, err=%v, 输出: %s",
			pid, err, strings.TrimSpace(string(out))))
	}

	// 轮询等待优雅退出，已退出的进程树无需再等固定 2 秒
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if allProcessesExited(pid, descendants) {
			slog.Debug(fmt.Sprintf("进程树已优雅退出，pid=%d", pid))
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 第二步：强制终止仍存活的进程
	slog.Warn(fmt.Sprintf("强制终止进程树: pid=%d", pid))
	if model.IsPidAlive(pid) {
		c = exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T", "/F")
		if out, err := c.CombinedOutput(); err != nil {
			slog.Error(fmt.Sprintf("强制终止进程树失败: pid=%d, 输出: %s", pid, strings.TrimSpace(string(out))), "err", err)
		}
	}

	// 防御性兜底：若根节点已先行退出（导致 taskkill /T 无法执行）或 taskkill 后仍有孤儿子孙进程残留，逐个强制终止
	for _, dp := range descendants {
		if model.IsPidAlive(dp) {
			slog.Warn(fmt.Sprintf("强制终止残留子进程: pid=%d", dp))
			forceKillProcess(dp)
		}
	}
}

// collectDescendants 递归收集 pid 的所有子孙进程 PID。
func collectDescendants(pid int) []int {
	var result []int
	procs, err := process.Processes()
	if err != nil {
		return result
	}
	children := findChildren(procs, pid)
	for _, child := range children {
		result = append(result, child)
		result = append(result, collectDescendants(child)...)
	}
	return result
}

// findChildren 返回 procs 中所有父进程为 parentPid 的进程 PID。
func findChildren(procs []*process.Process, parentPid int) []int {
	var children []int
	for _, proc := range procs {
		ppid, err := proc.Ppid()
		if err != nil {
			continue
		}
		if ppid == int32(parentPid) {
			children = append(children, int(proc.Pid))
		}
	}
	return children
}

// allProcessesExited 检查根进程及所有子孙进程是否都已退出。
func allProcessesExited(rootPid int, descendants []int) bool {
	if model.IsPidAlive(rootPid) {
		return false
	}
	for _, dp := range descendants {
		if model.IsPidAlive(dp) {
			return false
		}
	}
	return true
}

// findTargetChildProcess 查找 cmd /c start 启动的真实子进程（过滤 conhost.exe）。
func findTargetChildProcess(pid int) int {
	procs, err := process.Processes()
	if err != nil {
		return 0
	}
	for _, proc := range procs {
		ppid, err := proc.Ppid()
		if err != nil {
			continue
		}
		if ppid == int32(pid) {
			name, _ := proc.Name()
			if strings.ToLower(name) != "conhost.exe" {
				return int(proc.Pid)
			}
		}
	}
	return 0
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
