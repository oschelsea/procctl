package process

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"process-controller-go/model"
)

// AutoRestarter 自动重启服务。
type AutoRestarter struct {
	processManager *ProcessManager

	mu           sync.Mutex
	restartTasks map[string]bool

	stopOnce sync.Once
	stopCh   chan struct{}
}

// NewAutoRestarter 创建自动重启服务。
func NewAutoRestarter(pm *ProcessManager) *AutoRestarter {
	return &AutoRestarter{
		processManager: pm,
		restartTasks:   map[string]bool{},
		stopCh:         make(chan struct{}),
	}
}

// Start 启动自动重启服务（每 10 秒检查一次）。
func (a *AutoRestarter) Start() {
	slog.Info("启动自动重启服务")
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-a.stopCh:
				return
			case <-ticker.C:
				a.checkAndRestartProcesses()
			}
		}
	}()
}

// Stop 停止自动重启服务。
func (a *AutoRestarter) Stop() {
	a.stopOnce.Do(func() {
		slog.Info("停止自动重启服务")
		close(a.stopCh)
	})
}

// checkAndRestartProcesses 检查并重启崩溃/不健康的进程。
func (a *AutoRestarter) checkAndRestartProcesses() {
	slog.Debug("检查需要重启的进程")
	const stabilityThreshold = 60 * time.Minute
	now := time.Now()

	for _, p := range a.processManager.GetAllProcesses() {
		cfg := p.Config()
		name := cfg.Name

		// 稳定运行超过 1 小时则重置重启计数
		if p.GetStatus() == model.Running && !p.GetStartTime().IsZero() && p.GetRestartCount() > 0 {
			if p.GetStartTime().Add(stabilityThreshold).Before(now) {
				slog.Info(fmt.Sprintf("进程 %s 已稳定运行超过 %d 分钟，重置重启计数", name, 60))
				p.ResetRestartCount()
			}
		}

		// 进程正在启停中，跳过
		lock := a.processManager.getProcessLock(name)
		if !lock.TryLock() {
			slog.Debug(fmt.Sprintf("进程 %s 正在执行启停中，不能执行重启检测", name))
			continue
		}
		lock.Unlock()

		if !cfg.IsAutoRestart() {
			continue
		}

		isCrashed := p.GetStatus() == model.Crashed
		isUnhealthy := p.GetStatus() == model.Running && p.IsHealthy() != nil && !*p.IsHealthy()
		if !isCrashed && !isUnhealthy {
			continue
		}

		if cfg.GetMaxRestartCount() >= 0 && p.GetRestartCount() >= cfg.GetMaxRestartCount() {
			slog.Warn(fmt.Sprintf("进程已达到最大重启次数，不再自动重启: %s, 当前: %d, 最大: %d",
				name, p.GetRestartCount(), cfg.GetMaxRestartCount()))
			continue
		}

		reason := "unhealthy"
		if isCrashed {
			reason = "crashed"
		}
		a.scheduleRestart(p, reason)
	}
}

// scheduleRestart 调度进程重启任务。
func (a *AutoRestarter) scheduleRestart(p *model.ManagedProcess, reason string) {
	name := p.Config().Name

	a.mu.Lock()
	if a.restartTasks[name] {
		a.mu.Unlock()
		slog.Debug(fmt.Sprintf("进程 %s 已有重启任务在执行中，跳过本次重启", name))
		return
	}
	a.restartTasks[name] = true
	a.mu.Unlock()

	restartInterval := time.Duration(p.Config().GetRestartInterval()) * time.Millisecond
	// 启动不到 1 分钟就崩溃，则至少等待 1 分钟再重启
	if !p.GetStartTime().IsZero() && p.GetStartTime().After(time.Now().Add(-time.Minute)) {
		if restartInterval < time.Minute {
			restartInterval = time.Minute
		}
	}

	slog.Info(fmt.Sprintf("准备重启进程: %s, 原因: %s, 当前重启次数: %d, 重启间隔: %dms",
		name, reason, p.GetRestartCount(), restartInterval.Milliseconds()))

	p.IncrementRestartCount()
	currentCount := p.GetRestartCount()

	go func() {
		defer a.markDone(name)

		select {
		case <-a.stopCh:
			return
		case <-time.After(restartInterval):
		}

		success := a.processManager.restartProcess(p, false)
		if success {
			slog.Info(fmt.Sprintf("进程自动重启成功: %s, 重启次数: %d", name, currentCount))
		} else {
			p.DecrementRestartCount()
			slog.Error("进程自动重启失败: " + name)
		}
	}()
}

// markDone 标记进程的重启任务已完成。
func (a *AutoRestarter) markDone(name string) {
	a.mu.Lock()
	delete(a.restartTasks, name)
	a.mu.Unlock()
}
