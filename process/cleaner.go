package process

import (
	"fmt"
	"log/slog"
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

// NewProcessCleaner 创建进程清理服务。registry 可为 nil。
func NewProcessCleaner(registry *PidRegistry) *ProcessCleaner {
	return &ProcessCleaner{registry: registry}
}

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
	// 若配置了优雅关闭命令，先尝试执行，并等待一段时间让目标进程退出
	if strings.TrimSpace(cfg.ShutdownCommand) != "" {
		pm.TryGracefulShutdown(cfg)
		gracefulWait := time.Duration(cfg.GetShutdownTimeout()) * time.Millisecond
		if gracefulWait <= 0 {
			gracefulWait = 3 * time.Second
		}
		time.Sleep(gracefulWait)
	}

	pidSources := map[int]string{}

	// 1. PID 注册表：本控制器启动过的进程，精确定位
	if rec, ok := c.registry.Get(cfg.Name); ok && rec.Pid > 0 {
		if model.IsPidAlive(rec.Pid) && c.verifyRegisteredProcess(rec) {
			pidSources[rec.Pid] = "PID注册表"
		} else {
			slog.Debug(fmt.Sprintf("注册表中的进程记录已失效，移除: %s, PID: %d", cfg.Name, rec.Pid))
			c.registry.Remove(cfg.Name)
		}
	}

	// 2. 命令行关键字：用户显式配置的兜底匹配
	for _, pid := range c.findProcessesByCommandLineKeywords(cfg) {
		if _, ok := pidSources[pid]; !ok {
			pidSources[pid] = "命令行关键字"
		}
	}

	// 3. 健康检查端口：默认仅告警不杀（避免误杀占用端口的无关程序）；
	// 显式配置 cleanupByPort: true 的进程恢复按端口匹配清理，
	// 用于清理非本控制器启动的进程。
	if cfg.HealthCheckPort > 0 {
		for _, pid := range c.findProcessesByPort(cfg.HealthCheckPort) {
			if pid <= 0 {
				continue
			}
			if _, ok := pidSources[pid]; ok {
				continue
			}
			if cfg.IsCleanupByPort() {
				pidSources[pid] = "健康检查端口"
			} else {
				slog.Warn(fmt.Sprintf("端口 %d 上有监听进程 (PID: %d)，但不在本控制器的启动记录中，为避免误杀已跳过",
					cfg.HealthCheckPort, pid))
			}
		}
	}

	for pid, source := range pidSources {
		if pm.IsManagedRunning(cfg.Name, pid) {
			slog.Info(fmt.Sprintf("PID %d 是当前正在管理的进程，跳过清理: %s", pid, cfg.Name))
			continue
		}
		slog.Info(fmt.Sprintf("发现遗留进程，PID: %d, 名称: %s, 来源: %s", pid, cfg.Name, source))
		// 注册表来源的进程由本控制器启动（记录的是直接子进程，可能是 cmd /c 等包装器），按整棵进程树终止
		c.shutdownProcess(pid, cfg, source == "PID注册表")
		if source == "PID注册表" && !model.IsPidAlive(pid) {
			c.registry.Remove(cfg.Name)
		}
	}
}

// verifyRegisteredProcess 通过进程创建时间校验注册表记录，防止 PID 复用导致误杀。
func (c *ProcessCleaner) verifyRegisteredProcess(rec PidRecord) bool {
	proc, err := gopsprocess.NewProcess(int32(rec.Pid))
	if err != nil {
		return false
	}
	createTime, err := proc.CreateTime()
	if err != nil || createTime <= 0 {
		// 无法获取创建时间时信任注册表
		return true
	}
	delta := rec.StartedAt.UnixMilli() - createTime
	if delta < 0 {
		delta = -delta
	}
	return delta < 5000
}

// findProcessesByCommandLineKeywords 通过命令行关键字查找进程 PID。
func (c *ProcessCleaner) findProcessesByCommandLineKeywords(cfg *config.ProcessConfig) []int {
	keywords := cfg.FindProcessCommandLineKeywords
	if len(keywords) == 0 {
		return nil
	}

	var pids []int
	procs, err := gopsprocess.Processes()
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
func (c *ProcessCleaner) shutdownProcess(pid int, cfg *config.ProcessConfig, treeKill bool) {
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
	gracefulTimeout := 5 * time.Second
	if cfg != nil && cfg.GetShutdownTimeout() > 0 {
		gracefulTimeout = time.Duration(cfg.GetShutdownTimeout()) * time.Millisecond
		if gracefulTimeout < time.Second {
			gracefulTimeout = time.Second
		}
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
