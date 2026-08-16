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

	"procctl/config"
	"procctl/model"
)

var isWindows = runtime.GOOS == "windows"

// restartGracePeriod 重启时停止旧进程与启动新进程之间的等待时间。
const restartGracePeriod = 1 * time.Second

// ProcessManager 进程管理器。
type ProcessManager struct {
	mu        sync.RWMutex
	processes map[string]*model.ManagedProcess

	lockMu sync.Mutex
	locks  map[string]*sync.Mutex

	healthChecker *HealthChecker
	registry      *PidRegistry

	// restartNotify 崩溃/不健康事件通知回调，由自动重启服务注册，
	// 事件发生时即时触发检查，避免依赖固定周期的轮询。
	restartNotify func()
}

// NewProcessManager 创建进程管理器。
func NewProcessManager() *ProcessManager {
	return &ProcessManager{
		processes: map[string]*model.ManagedProcess{},
		locks:     map[string]*sync.Mutex{},
	}
}

// SetPidRegistry 设置 PID 注册表（可选，nil 表示不启用）。
// 必须在 Initialize 之前调用，初始化完成后不得再修改。
func (m *ProcessManager) SetPidRegistry(registry *PidRegistry) {
	m.registry = registry
}

// SetRestartNotify 注册崩溃/不健康事件通知回调。
// 进程崩溃或健康检查判死时，管理器调用该回调，使自动重启服务无需等待轮询周期。
// 必须在 Start 之前调用，初始化完成后不得再修改。
func (m *ProcessManager) SetRestartNotify(fn func()) {
	m.restartNotify = fn
}

// notifyRestart 触发重启检查通知（未注册回调时忽略）。
func (m *ProcessManager) notifyRestart() {
	if m.restartNotify != nil {
		m.restartNotify()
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
// 无依赖的进程并行启动，有依赖的进程随后按优先级顺序启动。
func (m *ProcessManager) StartAll() {
	autoStart := m.sortedByPriority(func(p *model.ManagedProcess) bool {
		return p.Config().IsAutoStart() && p.Config().IsEnabled()
	})

	var independent, dependent []*model.ManagedProcess
	for _, p := range autoStart {
		if len(p.Config().Dependencies) == 0 {
			independent = append(independent, p)
		} else {
			dependent = append(dependent, p)
		}
	}

	if len(independent) > 0 {
		var wg sync.WaitGroup
		for _, p := range independent {
			wg.Add(1)
			go func(p *model.ManagedProcess) {
				defer wg.Done()
				m.startProcessWithDependencies(p)
			}(p)
		}
		wg.Wait()
	}

	for _, p := range dependent {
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

// StopAll 停止所有运行中或已崩溃的进程（按优先级逆序）。
// 同时将 Crashed 状态的进程置为 Stopped，防止自动重启服务将其重新拉起。
func (m *ProcessManager) StopAll() {
	toStop := m.sortedByPriority(func(p *model.ManagedProcess) bool {
		st := p.GetStatus()
		return (st == model.Running || st == model.Crashed) && p.Config().IsEnabled()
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

// StartProcess 按名称启动进程（用户主动操作），同时重置重启计数。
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
	// 用户主动启动：重置重启计数（atomic 操作，与自动重启服务的短暂竞态可接受）
	p.ResetRestartCount()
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

// RestartProcess 按名称重启进程（用户主动操作），同时重置重启计数。
func (m *ProcessManager) RestartProcess(name string) bool {
	slog.Info("重启进程: " + name)
	p := m.GetProcess(name)
	if p == nil {
		slog.Error("进程不存在: " + name)
		return false
	}
	// 用户主动重启：重置重启计数（atomic 操作，与自动重启服务的短暂竞态可接受）
	p.ResetRestartCount()
	return m.restartProcess(p, true)
}

// startProcess 启动进程（加锁）。
func (m *ProcessManager) startProcess(p *model.ManagedProcess) bool {
	lock := m.getProcessLock(p.Config().Name)
	lock.Lock()
	ok := m.doStartProcess(p)
	lock.Unlock()
	// 启动后立即崩溃：通知自动重启服务尽快安排重试（仍受重启间隔节流）
	if !ok && p.GetStatus() == model.Crashed {
		m.notifyRestart()
	}
	return ok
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

	cmd, closers, err := m.buildCmd(cfg)
	if err != nil {
		slog.Error(fmt.Sprintf("创建进程失败: %s", name), "err", err)
		return false
	}

	if err := cmd.Start(); err != nil {
		slog.Error(fmt.Sprintf("启动进程失败: %s", name), "err", err)
		closeClosers(closers)
		// 标记为崩溃：让自动重启服务把本次启动尝试计入重启次数，
		// 使 maxRestartCount 对“命令始终无效”的场景也能生效，避免无限重试
		p.SetStatus(model.Crashed)
		return false
	}

	// 先登记 cmd 与启动时间，使监控协程能正确识别进程归属，
	// 且重启节流（1 分钟内崩溃至少等 1 分钟）对立即崩溃的场景同样有效。
	p.SetCmd(cmd)
	p.SetOutputClosers(closers)
	p.SetStartTime(time.Now())

	// 通过 exited 通道精确检测“启动后立即退出”（不依赖 kill(pid,0)，
	// 该方式在 Unix 上对僵尸进程无效）。
	exited := make(chan int, 1)
	m.monitorProcessExit(p, cmd, exited)

	select {
	case exitCode := <-exited:
		// 进程在启动后 100ms 内退出：同步确定最终状态，
		// 避免依赖监控协程的异步更新导致状态与重启计数判断出现竞态。
		if exitCode == 0 && !cfg.IsRestartOnNormalExit() {
			slog.Info(fmt.Sprintf("进程启动后立即正常退出: %s, 退出码: 0", name))
			p.SetStatus(model.Stopped)
		} else {
			slog.Error(fmt.Sprintf("进程启动后立即异常退出: %s, 退出码: %d", name, exitCode))
			p.SetStatus(model.Crashed)
		}
		p.SetCmd(nil)
		return false
	case <-time.After(100 * time.Millisecond):
	}

	// 100ms 已过，再次非阻塞检查：防止进程恰好在超时后、此处之前退出，
	// 监控协程已将状态设为 Stopped/Crashed，此时不应覆盖为 Running。
	select {
	case exitCode := <-exited:
		if exitCode == 0 && !cfg.IsRestartOnNormalExit() {
			slog.Info(fmt.Sprintf("进程启动后立即正常退出: %s, 退出码: 0", name))
			p.SetStatus(model.Stopped)
		} else {
			slog.Error(fmt.Sprintf("进程启动后立即异常退出: %s, 退出码: %d", name, exitCode))
			p.SetStatus(model.Crashed)
		}
		p.SetCmd(nil)
		return false
	default:
	}

	p.SetStatus(model.Running)
	p.SetDepStartFailed(false)
	if m.registry != nil {
		m.registry.Record(name, cmd.Process.Pid)
	}

	if cfg.HealthCheckPort > 0 {
		m.healthChecker.StartProcessHealthCheck(p)
	}

	slog.Info(fmt.Sprintf("进程启动成功: %s, PID: %d", name, cmd.Process.Pid))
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
				p.SetDepStartFailed(true)
				return false
			}
			if !m.isProcessRunningSuccessfully(dep) {
				slog.Info(fmt.Sprintf("依赖进程 %s 未运行，先启动它", depName))
				if !m.startProcessWithDependencies(dep) && !m.isProcessRunningSuccessfully(dep) {
					slog.Error(fmt.Sprintf("启动依赖进程失败: %s (被 %s 依赖)", depName, name))
					p.SetDepStartFailed(true)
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
		remaining := time.Until(deadline)
		if remaining <= 0 {
			slog.Warn(fmt.Sprintf("等待进程 %s 健康检测结果超时，最大等待时间: %dms", cfg.Name, maxWait.Milliseconds()))
			return false
		}
		wait := time.Second
		if remaining < wait {
			wait = remaining
		}
		// 监听健康状态变化信号及时唤醒（SetHealthy/ResetHealthCheckInfo 会发出信号），
		// 兜底超时防止信号丢失，避免固定间隔轮询。
		select {
		case <-p.HealthWait():
		case <-time.After(wait):
		}
	}
	return p.IsHealthy() != nil && *p.IsHealthy()
}

// monitorProcessExit 监控进程退出。进程退出后通过 exited 通道上报退出码
// （缓冲通道，启动侧超时未接收也不阻塞），并在持有进程锁的情况下更新状态与注册表。
func (m *ProcessManager) monitorProcessExit(p *model.ManagedProcess, cmd *exec.Cmd, exited chan int) {
	cfg := p.Config()
	name := cfg.Name
	go func() {
		// 可见控制台模式：找到真实子进程并监控子进程而非 cmd 包装进程
		if cfg.VisibleConsole && isWindows {
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if targetPid := findTargetChildProcess(cmd.Process.Pid); targetPid > 0 {
					p.SetChildPid(targetPid)
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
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

		// 上报退出码（启动侧用它检测“启动后立即退出”并同步确定状态）
		exited <- exitCode

		lock := m.getProcessLock(name)
		lock.Lock()
		crashed := false
		defer func() {
			lock.Unlock()
			// 崩溃事件即时通知自动重启服务，避免等待轮询周期。
			// 同时检查最终状态：启动侧处理“启动后立即退出”时本协程可能晚于
			// 通知执行，此处确保锁释放后仍能补发一次通知，防止检查被锁跳过。
			if crashed || p.GetStatus() == model.Crashed {
				m.notifyRestart()
			}
		}()

		// 无论走哪条退出路径，都关闭本次启动打开的输出文件句柄
		p.CloseOutputClosers()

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
		if m.registry != nil {
			m.registry.Remove(name)
		}

		// 退出码语义：0 视为正常退出（状态 STOPPED，不触发自动重启，
		// 除非配置 restartOnNormalExit: true）；非零视为崩溃，进入自动重启流程。
		if exitCode == 0 && !cfg.IsRestartOnNormalExit() {
			slog.Info(fmt.Sprintf("进程正常退出: %s, pid:%d", name, cmd.Process.Pid))
			p.SetStatus(model.Stopped)
		} else {
			slog.Error(fmt.Sprintf("进程异常退出: %s, pid:%d, 退出码: %d, 当前状态: %s", name, cmd.Process.Pid, exitCode, p.GetStatus()))
			p.SetStatus(model.Crashed)
			crashed = true
		}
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
	cfg := p.Config()
	name := cfg.Name

	switch p.GetStatus() {
	case model.Running:
		slog.Info("停止进程: " + name)

		m.healthChecker.StopProcessHealthCheck(name)

		cmd := p.GetCmd()

		// 先执行优雅关闭命令，并给进程留出自行退出的时间，超时后再强制终止
		if strings.TrimSpace(cfg.ShutdownCommand) != "" {
			m.TryGracefulShutdown(cfg)
			deadline := time.Now().Add(time.Duration(cfg.GetShutdownTimeout()) * time.Millisecond)
			// 同时检查 exited 标记：Unix 上僵尸进程 IsPidAlive 返回 true，
			// 但 cmd.Wait 返回后 exited 已置位，以此避免误判为仍存活。
			for cmd != nil && cmd.Process != nil && !p.HasExited() && model.IsPidAlive(cmd.Process.Pid) && time.Now().Before(deadline) {
				time.Sleep(200 * time.Millisecond)
			}
		}

		if cmd != nil && cmd.Process != nil && !p.HasExited() && model.IsPidAlive(cmd.Process.Pid) {
			killProcessTree(cmd)
		}

		if m.registry != nil {
			m.registry.Remove(name)
		}
		p.SetCmd(nil)
		p.SetStatus(model.Stopped)
		slog.Info("进程已停止: " + name)
		return true
	case model.Crashed:
		// 进程已自行退出，清除崩溃状态，避免自动重启服务将其重新拉起
		slog.Info(fmt.Sprintf("进程 %s 已退出，清除崩溃状态", name))
		m.healthChecker.StopProcessHealthCheck(name)
		if m.registry != nil {
			m.registry.Remove(name)
		}
		p.SetCmd(nil)
		p.SetStatus(model.Stopped)
		return true
	default:
		slog.Debug(fmt.Sprintf("进程已经处于停止状态，无需重复停止: %s", name))
		return true
	}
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

	time.Sleep(restartGracePeriod)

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

// buildCmd 构建并配置进程命令，返回命令及需要负责关闭的输出文件句柄。
func (m *ProcessManager) buildCmd(cfg *config.ProcessConfig) (*exec.Cmd, []io.Closer, error) {
	dir, err := m.setupWorkingDirectory(cfg)
	if err != nil {
		return nil, nil, err
	}
	args := m.buildCommand(cfg)
	slog.Info(fmt.Sprintf("启动进程:%s, 执行命令: [%s]", cfg.Name, strings.Join(args, " ")))

	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = m.buildEnv(cfg)
	setupSysProcAttr(cmd)
	closers := m.configureOutputRedirection(cmd, cfg)
	return cmd, closers, nil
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
		slog.Warn(fmt.Sprintf("工作目录不存在，将自动创建: %s (绝对路径: %s)", cfg.WorkingDirectory, dir))
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", fmt.Errorf("无法创建工作目录: %s: %w", cfg.WorkingDirectory, err)
		}
	}
	return dir, nil
}

// buildEnv 构建环境变量列表（继承系统环境并用配置覆盖，按键排序保证确定性）。
// Windows 环境变量不区分大小写，按大小写不敏感方式合并，避免产生重复键。
func (m *ProcessManager) buildEnv(cfg *config.ProcessConfig) []string {
	base := os.Environ()
	if len(cfg.Environment) == 0 {
		return base
	}

	merged := make(map[string]string, len(base)+len(cfg.Environment))
	displayKeys := make(map[string]string, len(base)+len(cfg.Environment))
	indexKey := func(k string) string {
		if isWindows {
			return strings.ToUpper(k)
		}
		return k
	}

	for _, kv := range base {
		i := strings.IndexByte(kv, '=')
		if i < 0 {
			continue
		}
		k, v := kv[:i], kv[i+1:]
		idx := indexKey(k)
		displayKeys[idx] = k
		merged[idx] = v
	}
	for k, v := range cfg.Environment {
		idx := indexKey(k)
		displayKeys[idx] = k
		merged[idx] = v
	}

	env := make([]string, 0, len(merged))
	for idx, v := range merged {
		env = append(env, displayKeys[idx]+"="+v)
	}
	sort.Strings(env)
	return env
}

// configureOutputRedirection 配置输出重定向，返回打开的文件句柄以便进程退出后关闭。
func (m *ProcessManager) configureOutputRedirection(cmd *exec.Cmd, cfg *config.ProcessConfig) []io.Closer {
	var closers []io.Closer
	openTracked := func(path string) io.Writer {
		w, f := m.openOutputFile(path)
		if f != nil {
			closers = append(closers, f)
		}
		return w
	}

	if cfg.RedirectOutput {
		if strings.TrimSpace(cfg.StdoutFile) != "" {
			cmd.Stdout = openTracked(cfg.StdoutFile)
			slog.Info(fmt.Sprintf("进程:%s, 重定向标准输出到文件: %s", cfg.Name, cfg.StdoutFile))
		} else {
			cmd.Stdout = io.Discard
			slog.Info(fmt.Sprintf("进程:%s, 禁用标准输出", cfg.Name))
		}

		if cfg.RedirectErrorToStdout {
			cmd.Stderr = cmd.Stdout
			slog.Info(fmt.Sprintf("进程:%s, 重定向错误输出到标准输出", cfg.Name))
		} else if strings.TrimSpace(cfg.StderrFile) != "" {
			cmd.Stderr = openTracked(cfg.StderrFile)
			slog.Info(fmt.Sprintf("进程:%s, 重定向错误输出到文件: %s", cfg.Name, cfg.StderrFile))
		} else {
			cmd.Stderr = io.Discard
			slog.Info(fmt.Sprintf("进程:%s, 禁用错误输出", cfg.Name))
		}
	} else {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		slog.Debug(fmt.Sprintf("进程:%s, 未启用输出重定向，丢弃所有输出", cfg.Name))
	}
	return closers
}

// openOutputFile 打开输出文件（自动创建父目录），失败时返回 io.Discard。
func (m *ProcessManager) openOutputFile(path string) (io.Writer, *os.File) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0755)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		slog.Error("无法打开输出文件", "path", path, "err", err)
		return io.Discard, nil
	}
	return f, f
}

// IsManagedRunning 判断给定 PID 是否属于当前正在管理且运行中的进程。
func (m *ProcessManager) IsManagedRunning(name string, pid int) bool {
	p := m.GetProcess(name)
	if p == nil || pid <= 0 {
		return false
	}
	if p.GetStatus() != model.Running {
		return false
	}
	return p.GetPid() == pid || p.GetChildPid() == pid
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

// closeClosers 关闭一组输出文件句柄（用于启动失败时的清理）。
func closeClosers(closers []io.Closer) {
	for _, c := range closers {
		if c != nil {
			_ = c.Close()
		}
	}
}
