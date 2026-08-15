package model

import (
	"context"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"process-controller-go/config"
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

	restartCount atomic.Int32

	healthCheckCancel    context.CancelFunc
	healthy              *bool
	healthCheckFailCount atomic.Int32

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

// ResetRestartCount 重置重启次数。
func (m *ManagedProcess) ResetRestartCount() { m.restartCount.Store(0) }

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

// SetHealthy 设置健康检查结果。
func (m *ManagedProcess) SetHealthy(healthy bool) {
	m.mu.Lock()
	m.healthy = &healthy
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

// ResetHealthCheckInfo 重置健康检查状态。
func (m *ManagedProcess) ResetHealthCheckInfo() {
	m.mu.Lock()
	m.healthy = nil
	m.mu.Unlock()
	m.healthCheckFailCount.Store(0)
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
