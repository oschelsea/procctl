package process

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	gopsnet "github.com/shirou/gopsutil/v4/net"
	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/config"
	"procctl/model"
)

// ProcessCleaner 进程清理服务，用于清理上次未正常关闭的进程。
// 优先依据 PID 注册表精确定位本控制器启动过的进程；
// 命令行关键字为用户显式配置的兜底匹配；仅监听健康检查端口的未知进程不会被杀，避免误杀。
type ProcessCleaner struct {
	registry *PidRegistry
}

// CleanupSpecs 按不可变运行时配置清理旧控制器遗留的进程。
func (c *ProcessCleaner) CleanupSpecs(specs []config.ProcessSpec) {
	slog.Info("开始检查并清理上次未正常关闭的进程")
	var wg sync.WaitGroup
	for _, input := range specs {
		spec := input.Clone()
		if !spec.Enabled {
			continue
		}
		wg.Add(1)
		go func(spec config.ProcessSpec) {
			defer wg.Done()
			c.cleanupSpec(spec)
		}(spec)
	}
	wg.Wait()
	slog.Info("进程清理检查完成")
}

func (c *ProcessCleaner) cleanupSpec(spec config.ProcessSpec) {
	pids := map[int]string{}
	if rec, ok := c.registry.Get(spec.Name); ok && rec.Pid > 0 {
		if model.IsPidAlive(rec.Pid) && c.verifyRegisteredProcessSpec(rec, spec) {
			pids[rec.Pid] = "PID注册表"
		} else {
			c.registry.Remove(spec.Name)
		}
	}
	for _, pid := range c.findProcessesByKeywords(spec.Cleanup.CommandLineKeywords) {
		if _, exists := pids[pid]; !exists {
			pids[pid] = "命令行关键字"
		}
	}
	if spec.Health.Type != config.HealthDisabled {
		if _, portText, err := net.SplitHostPort(spec.Health.Address); err == nil {
			if port, parseErr := strconv.Atoi(portText); parseErr == nil && port > 0 {
				for _, pid := range c.findProcessesByPort(port) {
					if _, exists := pids[pid]; exists {
						continue
					}
					if spec.Cleanup.ByPort {
						pids[pid] = "健康检查端口"
					} else {
						slog.Warn("端口上存在未知监听进程，为避免误杀已跳过", "name", spec.Name, "port", port, "pid", pid)
					}
				}
			}
		}
	}
	if len(pids) > 0 && spec.Shutdown.Command != "" {
		ctx, cancel := context.WithTimeout(context.Background(), spec.Shutdown.Timeout)
		cmd := exec.CommandContext(ctx, spec.Shutdown.Command, spec.Shutdown.Args...)
		cmd.Dir = spec.Exec.WorkingDir
		cmd.Env = mergeEnvironment(spec.Exec.Environment)
		_ = cmd.Run()
		cancel()
	}
	for pid, source := range pids {
		slog.Info("发现遗留进程", "name", spec.Name, "pid", pid, "source", source)
		c.shutdownProcess(pid, spec.Shutdown.Timeout, source == "PID注册表")
		if source == "PID注册表" && !model.IsPidAlive(pid) {
			c.registry.Remove(spec.Name)
		}
	}
}

func (c *ProcessCleaner) verifyRegisteredProcessSpec(rec PidRecord, spec config.ProcessSpec) bool {
	if !c.verifyRegisteredProcess(rec) {
		return false
	}
	if rec.CommandFingerprint == "" {
		return c.verifyProcessCommand(rec.Pid, spec)
	}
	return rec.CommandFingerprint == launchFingerprint(spec) && c.verifyProcessCommand(rec.Pid, spec)
}

func (c *ProcessCleaner) verifyProcessCommand(pid int, spec config.ProcessSpec) bool {
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	actualExecutable, err := proc.Exe()
	if err != nil || actualExecutable == "" {
		slog.Warn("无法验证注册进程的可执行文件，为避免误杀已跳过", "name", spec.Name, "pid", pid, "err", err)
		return false
	}
	command := buildSpecCommand(spec)
	if len(command) == 0 || !sameProcessExecutable(actualExecutable, command[0]) {
		return false
	}
	actualArgs, err := proc.CmdlineSlice()
	if err != nil || len(actualArgs) == 0 {
		slog.Warn("无法验证注册进程的命令行，为避免误杀已跳过", "name", spec.Name, "pid", pid, "err", err)
		return false
	}
	position := 1
	for _, expected := range command[1:] {
		matched := false
		for position < len(actualArgs) {
			if normalizeCommandArg(actualArgs[position]) == normalizeCommandArg(expected) {
				matched = true
				position++
				break
			}
			position++
		}
		if !matched {
			return false
		}
	}
	return true
}

func sameProcessExecutable(actual, expected string) bool {
	if resolved, err := exec.LookPath(expected); err == nil {
		expected = resolved
	}
	actual = canonicalExecutablePath(actual)
	expected = canonicalExecutablePath(expected)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(actual, expected)
	}
	return actual == expected
}

func canonicalExecutablePath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}

func normalizeCommandArg(arg string) string {
	return strings.Trim(strings.TrimSpace(arg), "\"'")
}

func (c *ProcessCleaner) findProcessesByKeywords(keywords []string) []int {
	validKeywords := make([]string, 0, len(keywords))
	for _, keyword := range keywords {
		if strings.TrimSpace(keyword) != "" {
			validKeywords = append(validKeywords, keyword)
		}
	}
	if len(validKeywords) == 0 {
		return nil
	}
	var pids []int
	procs, err := gopsprocess.Processes()
	if err != nil {
		return nil
	}
	for _, proc := range procs {
		if int(proc.Pid) == os.Getpid() {
			continue
		}
		cmdline, err := proc.Cmdline()
		if err != nil || cmdline == "" {
			continue
		}
		matched := true
		for _, keyword := range validKeywords {
			if !strings.Contains(cmdline, keyword) {
				matched = false
				break
			}
		}
		if matched {
			pids = append(pids, int(proc.Pid))
		}
	}
	return pids
}

// NewProcessCleaner 创建进程清理服务。registry 可为 nil。
func NewProcessCleaner(registry *PidRegistry) *ProcessCleaner {
	return &ProcessCleaner{registry: registry}
}

// verifyRegisteredProcess 通过进程创建时间校验注册表记录，防止 PID 复用导致误杀。
func (c *ProcessCleaner) verifyRegisteredProcess(rec PidRecord) bool {
	proc, err := gopsprocess.NewProcess(int32(rec.Pid))
	if err != nil {
		return false
	}
	createTime, err := proc.CreateTime()
	if err != nil || createTime <= 0 {
		slog.Warn("无法验证 PID 注册记录的进程创建时间，为避免 PID 复用误杀已跳过", "pid", rec.Pid, "err", err)
		return false
	}
	delta := rec.StartedAt.UnixMilli() - createTime
	if delta < 0 {
		delta = -delta
	}
	return delta < 5000
}

// findProcessesByPort 通过端口查找进程 PID（使用 gopsutil 直接获取连接映射）。
func (c *ProcessCleaner) findProcessesByPort(port int) []int {
	var pids []int
	conns, err := gopsnet.Connections("tcp")
	if err != nil {
		slog.Error("查找端口连接时发生错误", "err", err)
		return pids
	}
	for _, conn := range conns {
		if conn.Status == "LISTEN" && conn.Laddr.Port == uint32(port) && conn.Pid > 0 {
			pids = append(pids, int(conn.Pid))
		}
	}
	return pids
}

// shutdownProcess 关闭进程（先优雅关闭，失败则强制关闭）。
// treeKill 为 true 时按整棵进程树终止（用于注册表来源、可能是包装器进程的 PID）。
func (c *ProcessCleaner) shutdownProcess(pid int, gracefulTimeout time.Duration, treeKill bool) {
	if !model.IsPidAlive(pid) && !treeKill {
		slog.Debug(fmt.Sprintf("进程不存在，PID: %d", pid))
		return
	}

	if treeKill {
		killProcessTreeByPid(pid)
		deadline := time.Now().Add(3 * time.Second)
		for model.IsPidAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if model.IsPidAlive(pid) {
			slog.Warn(fmt.Sprintf("终止进程树超时，PID: %d", pid))
		} else {
			slog.Info(fmt.Sprintf("进程树已终止，PID: %d", pid))
		}
		return
	}

	// 关键字来源的进程不一定由本控制器启动，只终止单个进程本身，
	// 不连带其子进程，避免影响无关进程树。
	if gracefulTimeout <= 0 {
		gracefulTimeout = 5 * time.Second
	}
	if gracefulTimeout < time.Second {
		gracefulTimeout = time.Second
	}

	if killProcessGracefully(pid) {
		slog.Info(fmt.Sprintf("尝试优雅关闭进程，PID: %d, 超时时间: %s", pid, gracefulTimeout))
		deadline := time.Now().Add(gracefulTimeout)
		for model.IsPidAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !model.IsPidAlive(pid) {
			slog.Info(fmt.Sprintf("进程已优雅关闭，PID: %d", pid))
			return
		}
	}

	slog.Info(fmt.Sprintf("强制关闭进程，PID: %d", pid))
	forceKillProcess(pid)

	deadline := time.Now().Add(3 * time.Second)
	for model.IsPidAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if model.IsPidAlive(pid) {
		slog.Warn(fmt.Sprintf("强制关闭进程超时，PID: %d", pid))
	}
}
