//go:build windows

package process

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v3/process"

	"process-controller-go/model"
)

// setupSysProcAttr 在 Windows 上无需特殊设置。
func setupSysProcAttr(cmd *exec.Cmd) {}

// killProcessTree 先尝试优雅终止，超时后强制终止进程树。
func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid

	descendants := collectDescendants(pid)
	slog.Info(fmt.Sprintf("准备终止进程树 pid=%d，共 %d 个进程", pid, len(descendants)+1))

	// 第一步：优雅终止（无 /F 的 taskkill /T 发送 WM_CLOSE）
	c := exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T")
	c.Stdout = nil
	c.Stderr = nil
	_ = c.Run()

	time.Sleep(2 * time.Second)

	// 检查是否所有进程都已退出
	if allProcessesExited(pid, descendants) {
		slog.Debug(fmt.Sprintf("进程树已优雅退出，pid=%d", pid))
		return
	}

	// 第二步：强制终止仍存活的进程
	slog.Warn(fmt.Sprintf("强制终止进程树: pid=%d", pid))
	c = exec.Command("taskkill", "/pid", strconv.Itoa(pid), "/T", "/F")
	c.Stdout = nil
	c.Stderr = nil
	if err := c.Run(); err != nil {
		slog.Error(fmt.Sprintf("强制终止进程树失败: pid=%d", pid), "err", err)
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
