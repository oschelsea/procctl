// Package process 实现进程的启停、监控、健康检查、自动重启与清理。
package process

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"process-controller-go/config"
	"process-controller-go/model"
)

var isWindows = runtime.GOOS == "windows"

// ProcessManager 进程管理器。
type ProcessManager struct {
	mu        sync.RWMutex
	processes map[string]*model.ManagedProcess

	lockMu sync.Mutex
	locks  map[string]*sync.Mutex

	healthChecker *HealthChecker
}

// NewProcessManager 创建进程管理器。
func NewProcessManager() *ProcessManager {
	return &ProcessManager{
		processes: map[string]*model.ManagedProcess{},
		locks:     map[string]*sync.Mutex{},
	}
}

// Initialize 初始化进程管理器。
func (m *ProcessManager) Initialize(configs []*config.ProcessConfig) {
	m.healthChecker = NewHealthChecker(m)
	m.mu.Lock()
	for _, cfg := range configs {
		m.processes[cfg.Name] = model.NewManagedProcess(cfg)
	}
	m.mu.Unlock()
	slog.Debug(fmt.Sprintf("初始化进程管理器，进程数量: %d", len(configs)))

	names := make([]string, 0, len(configs))
	for _, p := range m.allProcesses() {
		names = append(names, fmt.Sprintf("%s(%d)", p.Config().Name, p.Config().GetPriority()))
	}
	slog.Info("进程配置加载完成，优先级排序: " + strings.Join(names, ", "))
}

// StartAll 启动所有配置为自动启动且已启用的进程。
func (m *ProcessManager) StartAll() {
	autoStart := m.sortedByPriority(func(p *model.ManagedProcess) bool {
		return p.Config().IsAutoStart() && p.Config().IsEnabled()
	})
	for _, p := range autoStart {
		m.startProcessWithDependencies(p)
	}

	var disabled []string
	for _, p := range m.allProcesses() {
		if !p.Config().IsEnabled() {
			disabled = append(disabled, p.Config().Name)
		}
	}
	if len(disabled) > 0 {
		slog.Info("以下进程已被禁用，将不会启动: " + strings.Join(disabled, ", "))
	}
}

// StopAll 停止所有进程（按优先级逆序）。
func (m *ProcessManager) StopAll() {
	toStop := m.sortedByPriority(func(p *model.ManagedProcess) bool {
		return p.GetStatus() == model.Running && p.Config().IsEnabled()
	})
	sort.SliceStable(toStop, func(i, j int) bool {
		return toStop[i].Config().GetPriority() > toStop[j].Config().GetPriority()
	})
	for _, p := range toStop {
		m.stopProcess(p)
	}
}

// Stop 停止健康检查并停止所有进程。
func (m *ProcessManager) Stop() {
	if m.healthChecker != nil {
		m.healthChecker.Stop()
	}
	m.StopAll()
}

// StartProcess 按名称启动进程。
func (m *ProcessManager) StartProcess(name string) bool {
	p := m.GetProcess(name)
	if p == nil {
		slog.Error("进程不存在: " + name)
		return false
	}
	if !p.Config().IsEnabled() {
		slog.Warn(fmt.Sprintf("进程 %s 已被禁用，无法启动", name))
		return false
	}
	return m.startProcessWithDependencies(p)
}

// StopProcess 按名称停止进程。
func (m *ProcessManager) StopProcess(name string) bool {
	p := m.GetProcess(name)
	if p == nil {
		slog.Error("进程不存在: " + name)
		return false
	}
	return m.stopProcess(p)
}

// RestartProcess 按名称重启进程。
func (m *ProcessManager) RestartProcess(name string) bool {
	slog.Info("重启进程: " + name)
	p := m.GetProcess(name)
	if p == nil {
		slog.Error("进程不存在: " + name)
		return false
	}
	return m.restartProcess(p, true)
}

// startProcess 启动进程（加锁）。
func (m *ProcessManager) startProcess(p *model.ManagedProcess) bool {
	lock := m.getProcessLock(p.Config().Name)
	lock.Lock()
	defer lock.Unlock()
	return m.doStartProcess(p)
}

// doStartProcess 启动进程的内部实现（调用者需已持有锁）。
func (m *ProcessManager) doStartProcess(p *model.ManagedProcess) bool {
	cfg := p.Config()
	name := cfg.Name

	if !cfg.IsEnabled() {
		slog.Warn(fmt.Sprintf("进程 %s 已被禁用，无法启动", name))
		return false
	}

	status := p.GetStatus()
	if status != model.Stopped && status != model.Crashed {
		slog.Warn(fmt.Sprintf("进程状态不允许启动: %s, 当前状态: %s", name, status))
		return false
	}

	cmd, err := m.buildCmd(cfg)
	if err != nil {
		slog.Error(fmt.Sprintf("创建进程失败: %s", name), "err", err)
		return false
	}

	if err := cmd.Start(); err != nil {
		slog.Error(fmt.Sprintf("启动进程失败: %s", name), "err", err)
		return false
	}

	// 给进程一点时间启动，检查是否立即退出
	time.Sleep(100 * time.Millisecond)
	if !model.IsPidAlive(cmd.Process.Pid) {
		slog.Error("进程启动后立即退出: " + name)
		p.SetStatus(model.Crashed)
		_ = cmd.Wait()
		return false
	}

	p.SetCmd(cmd)
	p.SetStatus(model.Running)
	p.SetStartTime(time.Now())

	// 可见控制台：找到子进程并监控
	if cfg.VisibleConsole && isWindows {
		time.Sleep(1000 * time.Millisecond)
		if targetPid := findTargetChildProcess(cmd.Process.Pid); targetPid > 0 {
			p.SetChildPid(targetPid)
		}
	}

	// 监控进程退出
	m.monitorProcessExit(p, cmd)

	if cfg.HealthCheckPort > 0 {
		m.healthChecker.StartProcessHealthCheck(p)
		slog.Info(fmt.Sprintf("进程启动完成: %s, PID: %d, 健康检查已启动", name, cmd.Process.Pid))
	} else {
		slog.Info(fmt.Sprintf("进程启动完成: %s, PID: %d", name, cmd.Process.Pid))
	}
	return true
}

// startProcessWithDependencies 启动进程并处理依赖关系（当前进程最终加锁启动）。
func (m *ProcessManager) startProcessWithDependencies(p *model.ManagedProcess) bool {
	return m.startProcessWithDependenciesInternal(p, true)
}

// startProcessWithDependenciesInternal 启动进程并处理依赖关系。
// lockCurrent 为 false 时表示调用者已持有当前进程的锁，此时不再对当前进程加锁
// （依赖进程仍各自加锁，与当前进程不是同一把锁，不会死锁）。
func (m *ProcessManager) startProcessWithDependenciesInternal(p *model.ManagedProcess, lockCurrent bool) bool {
	name := p.Config().Name
	deps := p.Config().Dependencies
	if len(deps) > 0 {
		slog.Info(fmt.Sprintf("检查进程 %s 的依赖: %v", name, deps))
		for _, depName := range deps {
			dep := m.GetProcess(depName)
			if dep == nil {
				slog.Error(fmt.Sprintf("依赖进程不存在: %s (被 %s 依赖)", depName, name))
				return false
			}
			if !m.isProcessRunningSuccessfully(dep) {
				slog.Info(fmt.Sprintf("依赖进程 %s 未运行，先启动它", depName))
				if !m.startProcessWithDependencies(dep) {
					slog.Error(fmt.Sprintf("启动依赖进程失败: %s (被 %s 依赖)", depName, name))
					return false
				}
			}
		}
	}
	if lockCurrent {
		return m.startProcess(p)
	}
	return m.doStartProcess(p)
}

// isProcessRunningSuccessfully 检查进程是否正在运行且健康。
func (m *ProcessManager) isProcessRunningSuccessfully(p *model.ManagedProcess) bool {
	if p.GetStatus() != model.Running || !p.IsAlive() {
		return false
	}
	cfg := p.Config()
	if cfg.HealthCheckPort <= 0 {
		return true
	}

	maxWait := time.Duration(cfg.GetHealthCheckInitialDelay()+int64(cfg.GetMaxHealthCheckFailures())*cfg.GetHealthCheckInterval()) * time.Millisecond

	if !p.GetStartTime().IsZero() && time.Since(p.GetStartTime()) > maxWait {
		return p.IsHealthy() != nil && *p.IsHealthy()
	}

	deadline := time.Now().Add(maxWait)
	for p.IsHealthy() == nil {
		if p.GetStatus() != model.Running || !p.IsAlive() {
			return false
		}
		if time.Now().After(deadline) {
			slog.Warn(fmt.Sprintf("等待进程 %s 健康检测结果超时，最大等待时间: %dms", cfg.Name, maxWait.Milliseconds()))
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return p.IsHealthy() != nil && *p.IsHealthy()
}

// monitorProcessExit 监控进程退出。
func (m *ProcessManager) monitorProcessExit(p *model.ManagedProcess, cmd *exec.Cmd) {
	name := p.Config().Name
	go func() {
		// 可见控制台模式下监控子进程而非 cmd 进程
		if childPid := p.GetChildPid(); childPid > 0 {
			slog.Info(fmt.Sprintf("检测到可见控制台子进程，PID: %d，将监控子进程而非cmd进程", childPid))
			for model.IsPidAlive(childPid) {
				time.Sleep(200 * time.Millisecond)
			}
		}

		err := cmd.Wait()
		p.MarkExited()

		exitCode := 0
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				exitCode = ee.ExitCode()
			} else {
				exitCode = -1
			}
		}

		lock := m.getProcessLock(name)
		lock.Lock()
		defer lock.Unlock()

		// 执行 stop 时会将 cmd 置空、状态置为 stopped
		if p.GetCmd() == nil {
			slog.Debug("进程已被显式停止，忽略退出事件: " + name)
			return
		}
		// restart 场景：旧进程退出回调，已启动新进程
		if p.GetCmd() != cmd {
			slog.Info(fmt.Sprintf("先前的进程退出回调，已启动新的进程，忽略: %s", name))
			return
		}

		m.healthChecker.StopProcessHealthCheck(name)

		slog.Error(fmt.Sprintf("进程异常退出: %s, pid:%d, 退出码: %d, 当前状态: %s", name, cmd.Process.Pid, exitCode, p.GetStatus()))
		p.SetStatus(model.Crashed)
		p.SetCmd(nil)
	}()
}

// stopProcess 停止进程（加锁）。
func (m *ProcessManager) stopProcess(p *model.ManagedProcess) bool {
	lock := m.getProcessLock(p.Config().Name)
	lock.Lock()
	defer lock.Unlock()
	return m.doStopProcess(p)
}

// doStopProcess 停止进程的内部实现（调用者需已持有锁）。
func (m *ProcessManager) doStopProcess(p *model.ManagedProcess) bool {
	name := p.Config().Name

	if p.GetStatus() == model.Running {
		slog.Info("停止进程: " + name)

		m.healthChecker.StopProcessHealthCheck(name)

		m.TryGracefulShutdown(p.Config())

		cmd := p.GetCmd()
		if cmd != nil && cmd.Process != nil && model.IsPidAlive(cmd.Process.Pid) {
			killProcessTree(cmd)
		}

		p.SetCmd(nil)
		p.SetStatus(model.Stopped)
		slog.Info("进程已停止: " + name)
		return true
	}
	slog.Debug(fmt.Sprintf("进程已经处于停止状态，无需重复停止: %s", name))
	return true
}

// restartProcess 重启进程。
func (m *ProcessManager) restartProcess(p *model.ManagedProcess, checkDependencies bool) bool {
	name := p.Config().Name
	lock := m.getProcessLock(name)
	if !lock.TryLock() {
		slog.Warn(fmt.Sprintf("进程 %s 正在执行启停中，不能重复执行", name))
		return false
	}
	defer lock.Unlock()

	slog.Info(fmt.Sprintf("重启进程: %s (依赖检查: %v), 当前状态: %s", name, checkDependencies, p.GetStatus()))

	if !m.doStopProcess(p) {
		slog.Warn("停止进程失败，无法重启: " + name)
		return false
	}

	time.Sleep(1000 * time.Millisecond)

	if checkDependencies {
		// 已持有当前进程锁，避免 sync.Mutex 不可重入导致的死锁
		return m.startProcessWithDependenciesInternal(p, false)
	}
	return m.doStartProcess(p)
}

// TryGracefulShutdown 尝试执行优雅关闭命令。
func (m *ProcessManager) TryGracefulShutdown(cfg *config.ProcessConfig) bool {
	if strings.TrimSpace(cfg.ShutdownCommand) != "" {
		return m.executeGracefulShutdownCommand(cfg)
	}
	return false
}

// executeGracefulShutdownCommand 执行优雅关闭命令。
func (m *ProcessManager) executeGracefulShutdownCommand(cfg *config.ProcessConfig) bool {
	dir, err := m.setupWorkingDirectory(cfg)
	if err != nil {
		return false
	}

	commands := []string{cfg.ParsedShutdownCommand()}
	if cfg.ShutdownArgs != nil {
		commands = append(commands, cfg.ShutdownArgs...)
	}
	slog.Info("执行优雅关闭命令: " + strings.Join(commands, " "))

	cmd := exec.Command(commands[0], commands[1:]...)
	cmd.Dir = dir
	cmd.Env = m.buildEnv(cfg)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		slog.Error("执行优雅关闭命令失败", "err", err)
		return false
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
		return true
	case <-time.After(time.Duration(cfg.GetShutdownTimeout()) * time.Millisecond):
		_ = cmd.Process.Kill()
		return false
	}
}

// buildCmd 构建并配置进程命令。
func (m *ProcessManager) buildCmd(cfg *config.ProcessConfig) (*exec.Cmd, error) {
	dir, err := m.setupWorkingDirectory(cfg)
	if err != nil {
		return nil, err
	}
	args := m.buildCommand(cfg)
	slog.Info(fmt.Sprintf("启动进程:%s, 执行命令: [%s]", cfg.Name, strings.Join(args, " ")))

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = m.buildEnv(cfg)
	setupSysProcAttr(cmd)
	m.configureOutputRedirection(cmd, cfg)
	return cmd, nil
}

// buildCommand 构建命令列表，处理可见控制台的特殊情况。
func (m *ProcessManager) buildCommand(cfg *config.ProcessConfig) []string {
	commands := []string{}
	command := cfg.ParsedCommand()

	if cfg.VisibleConsole && isWindows {
		commands = append(commands, "cmd", "/c", "start", "/wait")
		title := cfg.DisplayName
		if title == "" {
			title = cfg.Name
		}
		commands = append(commands, "\""+title+"\"")
	}

	commands = append(commands, command)
	if cfg.Args != nil {
		commands = append(commands, cfg.Args...)
	}
	return commands
}

// setupWorkingDirectory 设置并确保工作目录存在，返回绝对路径。
func (m *ProcessManager) setupWorkingDirectory(cfg *config.ProcessConfig) (string, error) {
	dir := cfg.WorkingDirectoryFile()
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		slog.Warn(fmt.Sprintf("工作目录不存在，将自动创建: %s", cfg.WorkingDirectory))
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", fmt.Errorf("无法创建工作目录: %s: %w", cfg.WorkingDirectory, err)
		}
	}
	return dir, nil
}

// buildEnv 构建环境变量列表（继承系统环境并用配置覆盖）。
func (m *ProcessManager) buildEnv(cfg *config.ProcessConfig) []string {
	if cfg.Environment == nil {
		return os.Environ()
	}
	envMap := make(map[string]string)
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i >= 0 {
			envMap[kv[:i]] = kv[i+1:]
		}
	}
	for k, v := range cfg.Environment {
		envMap[k] = v
	}
	env := make([]string, 0, len(envMap))
	for k, v := range envMap {
		env = append(env, k+"="+v)
	}
	return env
}

// configureOutputRedirection 配置输出重定向。
func (m *ProcessManager) configureOutputRedirection(cmd *exec.Cmd, cfg *config.ProcessConfig) {
	if cfg.RedirectOutput {
		if strings.TrimSpace(cfg.StdoutFile) != "" {
			cmd.Stdout = m.openOutputFile(cfg.StdoutFile)
			slog.Info(fmt.Sprintf("进程:%s, 重定向标准输出到文件: %s", cfg.Name, cfg.StdoutFile))
		} else {
			cmd.Stdout = io.Discard
			slog.Info(fmt.Sprintf("进程:%s, 禁用标准输出", cfg.Name))
		}

		if cfg.RedirectErrorToStdout {
			cmd.Stderr = cmd.Stdout
			slog.Info(fmt.Sprintf("进程:%s, 重定向错误输出到标准输出", cfg.Name))
		} else if strings.TrimSpace(cfg.StderrFile) != "" {
			cmd.Stderr = m.openOutputFile(cfg.StderrFile)
			slog.Info(fmt.Sprintf("进程:%s, 重定向错误输出到文件: %s", cfg.Name, cfg.StderrFile))
		} else {
			cmd.Stderr = io.Discard
			slog.Info(fmt.Sprintf("进程:%s, 禁用错误输出", cfg.Name))
		}
	} else {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		slog.Info(fmt.Sprintf("进程:%s, 未启用输出重定向，禁用所有输出", cfg.Name))
	}
}

// openOutputFile 打开输出文件（自动创建父目录），失败时返回 io.Discard。
func (m *ProcessManager) openOutputFile(path string) io.Writer {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		slog.Error("无法打开输出文件", "path", path, "err", err)
		return io.Discard
	}
	return f
}

// GetAllProcesses 返回所有受管进程（副本）。
func (m *ProcessManager) GetAllProcesses() map[string]*model.ManagedProcess {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make(map[string]*model.ManagedProcess, len(m.processes))
	for k, v := range m.processes {
		result[k] = v
	}
	return result
}

// GetProcess 按名称获取受管进程。
func (m *ProcessManager) GetProcess(name string) *model.ManagedProcess {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.processes[name]
}

// getProcessLock 获取进程级锁，不存在则创建。
func (m *ProcessManager) getProcessLock(name string) *sync.Mutex {
	m.lockMu.Lock()
	defer m.lockMu.Unlock()
	l, ok := m.locks[name]
	if !ok {
		l = &sync.Mutex{}
		m.locks[name] = l
	}
	return l
}

// allProcesses 返回按优先级排序的所有进程。
func (m *ProcessManager) allProcesses() []*model.ManagedProcess {
	list := make([]*model.ManagedProcess, 0, len(m.processes))
	for _, p := range m.GetAllProcesses() {
		list = append(list, p)
	}
	sort.SliceStable(list, func(i, j int) bool {
		return list[i].Config().GetPriority() < list[j].Config().GetPriority()
	})
	return list
}

// sortedByPriority 返回按优先级排序且满足过滤条件的进程。
func (m *ProcessManager) sortedByPriority(filter func(*model.ManagedProcess) bool) []*model.ManagedProcess {
	result := make([]*model.ManagedProcess, 0)
	for _, p := range m.allProcesses() {
		if filter(p) {
			result = append(result, p)
		}
	}
	return result
}
