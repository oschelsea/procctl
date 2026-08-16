package model

import (
	"context"
	"io"
	"log/slog"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"procctl/config"
)

// ManagedProcess 被管理的进程信息。
type ManagedProcess struct {
	config *config.ProcessConfig

	mu             sync.RWMutex
	status         ProcessStatus
	cmd            *exec.Cmd
	childPid       int
	startTime      time.Time
	lastUpdateTime time.Time
	outputClosers  []io.Closer

	restartCount atomic.Int32

	// restartExhausted 标记重启次数已达上限，避免重复告警刷屏。
	restartExhausted atomic.Bool
	// depStartFailed 标记进程因依赖启动失败而未能启动，供自动重启服务定期重试。
	depStartFailed atomic.Bool

	healthCheckCancel    context.CancelFunc
	healthy              *bool
	healthCheckFailCount atomic.Int32

	// healthCh 在健康状态变化时关闭并重建，等待方可监听该通道及时感知。
	healthCh chan struct{}

	// exited 在进程退出监控协程中通过 cmd.Wait 返回后置为 true。
	exited atomic.Bool
}

// NewManagedProcess 创建受管进程。
func NewManagedProcess(cfg *config.ProcessConfig) *ManagedProcess {
	return &ManagedProcess{
		config:         cfg,
		status:         Stopped,
		lastUpdateTime: time.Now(),
	}
}

// Config 返回进程配置。
func (m *ManagedProcess) Config() *config.ProcessConfig { return m.config }

// GetStatus 返回进程状态。
func (m *ManagedProcess) GetStatus() ProcessStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// SetStatus 设置进程状态。
func (m *ManagedProcess) SetStatus(s ProcessStatus) {
	m.mu.Lock()
	m.status = s
	m.lastUpdateTime = time.Now()
	m.mu.Unlock()
}

// GetCmd 返回底层 exec.Cmd。
func (m *ManagedProcess) GetCmd() *exec.Cmd {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cmd
}

// SetCmd 设置底层 exec.Cmd。
func (m *ManagedProcess) SetCmd(cmd *exec.Cmd) {
	m.mu.Lock()
	if cmd != nil {
		m.cmd = cmd
		m.exited.Store(false)
	} else {
		m.cmd = nil
	}
	m.childPid = 0
	m.mu.Unlock()
}

// GetChildPid 返回可见控制台模式下监控的子进程 PID。
func (m *ManagedProcess) GetChildPid() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.childPid
}

// SetChildPid 设置可见控制台模式下监控的子进程 PID。
func (m *ManagedProcess) SetChildPid(pid int) {
	m.mu.Lock()
	m.childPid = pid
	m.mu.Unlock()
}

// GetStartTime 返回进程启动时间。
func (m *ManagedProcess) GetStartTime() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.startTime
}

// SetStartTime 设置进程启动时间。
func (m *ManagedProcess) SetStartTime(t time.Time) {
	m.mu.Lock()
	m.startTime = t
	m.lastUpdateTime = t
	m.mu.Unlock()
}

// GetLastUpdateTime 返回最后更新时间。
func (m *ManagedProcess) GetLastUpdateTime() time.Time {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastUpdateTime
}

// GetPid 返回进程 PID，未启动返回 -1。
func (m *ManagedProcess) GetPid() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cmd == nil || m.cmd.Process == nil {
		return -1
	}
	return m.cmd.Process.Pid
}

// GetRestartCount 返回重启次数。
func (m *ManagedProcess) GetRestartCount() int { return int(m.restartCount.Load()) }

// IncrementRestartCount 增加重启次数并返回新值。
func (m *ManagedProcess) IncrementRestartCount() int { return int(m.restartCount.Add(1)) }

// DecrementRestartCount 减少重启次数并返回新值。
func (m *ManagedProcess) DecrementRestartCount() int { return int(m.restartCount.Add(-1)) }

// ResetRestartCount 重置重启次数（同时清除“重启次数已达上限”标记）。
func (m *ManagedProcess) ResetRestartCount() {
	m.restartCount.Store(0)
	m.restartExhausted.Store(false)
}

// MarkRestartExhausted 标记重启次数已达上限；首次标记返回 true。
func (m *ManagedProcess) MarkRestartExhausted() bool {
	return !m.restartExhausted.Swap(true)
}

// IsRestartExhausted 返回重启次数是否已达上限。
func (m *ManagedProcess) IsRestartExhausted() bool { return m.restartExhausted.Load() }

// SetDepStartFailed 设置“依赖启动失败”标记。
func (m *ManagedProcess) SetDepStartFailed(failed bool) { m.depStartFailed.Store(failed) }

// IsDepStartFailed 返回是否因依赖启动失败而未能启动。
func (m *ManagedProcess) IsDepStartFailed() bool { return m.depStartFailed.Load() }

// IsAlive 检查进程是否仍在运行。
func (m *ManagedProcess) IsAlive() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.childPid > 0 {
		return IsPidAlive(m.childPid)
	}
	if m.cmd == nil || m.cmd.Process == nil {
		return false
	}
	if m.exited.Load() {
		return false
	}
	return true
}

// MarkExited 标记进程已退出（由退出监控协程调用）。
func (m *ManagedProcess) MarkExited() { m.exited.Store(true) }

// HasExited 返回进程是否已退出（cmd.Wait 已返回）。
// 用于 doStopProcess 中辅助判断：Unix 上僵尸进程 IsPidAlive 返回 true，
// 但 cmd.Wait 返回后本标记已置位，可避免不必要的强杀。
func (m *ManagedProcess) HasExited() bool { return m.exited.Load() }

// IsHealthy 返回健康检查结果；nil 表示尚未产生结果。
func (m *ManagedProcess) IsHealthy() *bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.healthy == nil {
		return nil
	}
	v := *m.healthy
	return &v
}

// SetHealthy 设置健康检查结果，并通知等待方。
func (m *ManagedProcess) SetHealthy(healthy bool) {
	m.mu.Lock()
	m.healthy = &healthy
	m.signalHealthChangedLocked()
	m.mu.Unlock()
}

// GetHealthCheckFailCount 返回健康检查失败次数。
func (m *ManagedProcess) GetHealthCheckFailCount() int {
	return int(m.healthCheckFailCount.Load())
}

// IncrementHealthCheckFailCount 增加健康检查失败次数。
func (m *ManagedProcess) IncrementHealthCheckFailCount() int {
	return int(m.healthCheckFailCount.Add(1))
}

// ResetHealthCheckFailCount 重置健康检查失败次数。
func (m *ManagedProcess) ResetHealthCheckFailCount() { m.healthCheckFailCount.Store(0) }

// ResetHealthCheckInfo 重置健康检查状态，并通知等待方。
func (m *ManagedProcess) ResetHealthCheckInfo() {
	m.mu.Lock()
	m.healthy = nil
	m.signalHealthChangedLocked()
	m.mu.Unlock()
	m.healthCheckFailCount.Store(0)
}

// HealthWait 返回健康状态变化信号通道；通道被关闭表示状态有更新，等待方应重新检查。
func (m *ManagedProcess) HealthWait() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.healthCh == nil {
		m.healthCh = make(chan struct{})
	}
	return m.healthCh
}

// signalHealthChangedLocked 关闭当前信号通道并重建（调用者需持有锁）。
func (m *ManagedProcess) signalHealthChangedLocked() {
	if m.healthCh != nil {
		close(m.healthCh)
	}
	m.healthCh = make(chan struct{})
}

// GetHealthCheckCancel 返回健康检查取消函数。
func (m *ManagedProcess) GetHealthCheckCancel() context.CancelFunc {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.healthCheckCancel
}

// SetHealthCheckCancel 设置健康检查取消函数。
func (m *ManagedProcess) SetHealthCheckCancel(cancel context.CancelFunc) {
	m.mu.Lock()
	m.healthCheckCancel = cancel
	m.mu.Unlock()
}

// CancelHealthCheck 原子地取消并清除健康检查取消函数。
func (m *ManagedProcess) CancelHealthCheck() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.healthCheckCancel != nil {
		m.healthCheckCancel()
		m.healthCheckCancel = nil
		return true
	}
	return false
}

// SetOutputClosers 记录本次启动打开的输出文件句柄。
func (m *ManagedProcess) SetOutputClosers(closers []io.Closer) {
	m.mu.Lock()
	m.outputClosers = closers
	m.mu.Unlock()
}

// CloseOutputClosers 关闭输出文件句柄（幂等）。
func (m *ManagedProcess) CloseOutputClosers() {
	m.mu.Lock()
	closers := m.outputClosers
	m.outputClosers = nil
	m.mu.Unlock()
	for _, c := range closers {
		if c == nil {
			continue
		}
		if err := c.Close(); err != nil {
			slog.Debug("关闭输出文件失败", "err", err)
		}
	}
}
