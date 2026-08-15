package process

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/shirou/gopsutil/v3/net"
	"github.com/shirou/gopsutil/v3/process"

	"process-controller-go/config"
	"process-controller-go/model"
)

// ProcessCleaner 进程清理服务，用于清理上次未正常关闭的进程。
type ProcessCleaner struct{}

// NewProcessCleaner 创建进程清理服务。
func NewProcessCleaner() *ProcessCleaner { return &ProcessCleaner{} }

// CleanupOrphanedProcesses 清理所有未正常关闭的进程。
func (c *ProcessCleaner) CleanupOrphanedProcesses(pm *ProcessManager) {
	slog.Info("开始检查并清理上次未正常关闭的进程")

	var wg sync.WaitGroup
	for _, p := range pm.GetAllProcesses() {
		cfg := p.Config()
		if !cfg.IsEnabled() {
			continue
		}
		wg.Add(1)
		go func(cfg *config.ProcessConfig) {
			defer wg.Done()
			c.cleanupOne(cfg, pm)
		}(cfg)
	}
	wg.Wait()
	slog.Info("进程清理检查完成")
}

func (c *ProcessCleaner) cleanupOne(cfg *config.ProcessConfig, pm *ProcessManager) {
	// 若配置了优雅关闭命令，先尝试执行
	if strings.TrimSpace(cfg.ShutdownCommand) != "" {
		pm.TryGracefulShutdown(cfg)
	}

	var allPids []int
	if cfg.HealthCheckPort > 0 {
		allPids = append(allPids, c.findProcessesByPort(cfg.HealthCheckPort)...)
	}
	allPids = append(allPids, c.findProcessesByCommandLineKeywords(cfg)...)

	seen := map[int]bool{}
	for _, pid := range allPids {
		if pid <= 0 || seen[pid] {
			continue
		}
		seen[pid] = true
		slog.Info(fmt.Sprintf("发现遗留进程，PID: %d, 名称: %s", pid, cfg.Name))
		c.shutdownProcess(pid, cfg)
	}
}

// findProcessesByCommandLineKeywords 通过命令行关键字查找进程 PID。
func (c *ProcessCleaner) findProcessesByCommandLineKeywords(cfg *config.ProcessConfig) []int {
	keywords := cfg.FindProcessCommandLineKeywords
	if len(keywords) == 0 {
		return nil
	}

	var pids []int
	procs, err := process.Processes()
	if err != nil {
		slog.Error("查找进程时发生错误", "err", err)
		return pids
	}
	for _, proc := range procs {
		cmdline, err := proc.Cmdline()
		if err != nil || cmdline == "" {
			continue
		}
		match := true
		for _, kw := range keywords {
			if !strings.Contains(cmdline, kw) {
				match = false
				break
			}
		}
		if match {
			pids = append(pids, int(proc.Pid))
		}
	}
	return pids
}

// findProcessesByPort 通过端口查找进程 PID（使用 gopsutil 直接获取连接映射）。
func (c *ProcessCleaner) findProcessesByPort(port int) []int {
	var pids []int
	conns, err := net.Connections("tcp")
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
func (c *ProcessCleaner) shutdownProcess(pid int, cfg *config.ProcessConfig) {
	if !model.IsPidAlive(pid) {
		slog.Debug(fmt.Sprintf("进程不存在，PID: %d", pid))
		return
	}

	gracefulTimeout := 5 * time.Second
	if cfg != nil && cfg.GetShutdownTimeout() > 0 {
		gracefulTimeout = time.Duration(cfg.GetShutdownTimeout()) * time.Millisecond
		if gracefulTimeout < time.Second {
			gracefulTimeout = time.Second
		}
	}

	if killProcessGracefully(pid) {
		slog.Debug(fmt.Sprintf("尝试优雅关闭进程，PID: %d, 超时时间: %s", pid, gracefulTimeout))
		deadline := time.Now().Add(gracefulTimeout)
		for model.IsPidAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !model.IsPidAlive(pid) {
			slog.Debug(fmt.Sprintf("进程已优雅关闭，PID: %d", pid))
			return
		}
	}

	slog.Debug(fmt.Sprintf("强制关闭进程，PID: %d", pid))
	forceKillProcess(pid)

	deadline := time.Now().Add(3 * time.Second)
	for model.IsPidAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if model.IsPidAlive(pid) {
		slog.Warn(fmt.Sprintf("强制关闭进程超时，PID: %d", pid))
	}
}
