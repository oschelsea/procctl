package process

import (
	"fmt"
	"log/slog"
	"sync"
	"time"

	"procctl/model"
)

// AutoRestarter 自动重启服务。
type AutoRestarter struct {
	processManager *ProcessManager

	mu           sync.Mutex
	restartTasks map[string]bool
	depRetryAt   map[string]time.Time

	wg sync.WaitGroup

	stopOnce sync.Once
	stopCh   chan struct{}
	notifyCh chan struct{}
}

// NewAutoRestarter 创建自动重启服务。
func NewAutoRestarter(pm *ProcessManager) *AutoRestarter {
	a := &AutoRestarter{
		processManager: pm,
		restartTasks:   map[string]bool{},
		depRetryAt:     map[string]time.Time{},
		stopCh:         make(chan struct{}),
		notifyCh:       make(chan struct{}, 1),
	}
	pm.SetRestartNotify(a.notify)
	return a
}

// notify 非阻塞通知立即执行一次重启检查；多个事件合并为一次检查。
func (a *AutoRestarter) notify() {
	select {
	case a.notifyCh <- struct{}{}:
	default:
	}
}

// Start 启动自动重启服务。
// 崩溃/不健康事件即时触发检查（notifyCh），10 秒 ticker 作为兜底
// （覆盖依赖重试到期、稳定性计数重置等场景）。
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
			case <-a.notifyCh:
				a.checkAndRestartProcesses()
			}
		}
	}()
}

// Stop 停止自动重启服务，并等待执行中的重启任务结束。
// 排队等待的重启任务收到停止信号后立即取消，不会在控制器退出后拉起新进程。
func (a *AutoRestarter) Stop() {
	a.stopOnce.Do(func() {
		slog.Info("停止自动重启服务")
		close(a.stopCh)
	})

	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		slog.Warn("等待重启任务超时，继续退出")
	}
}

// checkAndRestartProcesses 检查并重启崩溃/不健康/依赖启动失败的进程。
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

		// 进程正在启停中，跳过。
		// 注意：TryLock 后立即 Unlock 存在 TOCTOU 窗口，但这是可接受的——
		// restartTasks 去重 + restartProcess 内部 TryLock 双重防护确保不会重复执行。
		lock := a.processManager.getProcessLock(name)
		if !lock.TryLock() {
			slog.Debug(fmt.Sprintf("进程 %s 正在执行启停中，不能执行重启检测", name))
			continue
		}
		lock.Unlock()

		// 此前因依赖启动失败的进程，依赖就绪后定期重试启动
		if cfg.IsAutoStart() && p.IsDepStartFailed() && p.GetStatus() == model.Stopped {
			a.scheduleDepRetry(p)
			continue
		}

		if !cfg.IsAutoRestart() {
			continue
		}

		isCrashed := p.GetStatus() == model.Crashed
		isUnhealthy := p.GetStatus() == model.Running && p.IsHealthy() != nil && !*p.IsHealthy()
		if !isCrashed && !isUnhealthy {
			continue
		}

		if cfg.GetMaxRestartCount() >= 0 && p.GetRestartCount() >= cfg.GetMaxRestartCount() {
			if p.MarkRestartExhausted() {
				slog.Warn(fmt.Sprintf("进程已达到最大重启次数，不再自动重启: %s, 当前: %d, 最大: %d",
					name, p.GetRestartCount(), cfg.GetMaxRestartCount()))
			}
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

	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer a.markDone(name)

		select {
		case <-a.stopCh:
			p.DecrementRestartCount()
			return
		case <-time.After(restartInterval):
		}
		// 定时器触发后再次确认未收到停止信号，避免在控制器退出后拉起新进程
		select {
		case <-a.stopCh:
			p.DecrementRestartCount()
			return
		default:
		}

		success := a.processManager.restartProcess(p, false)
		if success {
			slog.Info(fmt.Sprintf("进程自动重启成功: %s, 重启次数: %d", name, currentCount))
			return
		}
		if p.GetStatus() == model.Crashed {
			// 进程被拉起但立即异常退出（或命令始终无效）：本次尝试计入重启次数、
			// 不回滚，保证 maxRestartCount 保护对“启动即崩溃”的场景生效，
			// 避免计数震荡导致无限重试
			slog.Error("进程自动重启失败（启动后立即退出）: " + name)
			return
		}
		p.DecrementRestartCount()
		slog.Error("进程自动重启失败: " + name)
	}()
}

// scheduleDepRetry 调度依赖启动失败进程的重试启动（按重启间隔节流）。
func (a *AutoRestarter) scheduleDepRetry(p *model.ManagedProcess) {
	name := p.Config().Name

	a.mu.Lock()
	if a.restartTasks[name] {
		a.mu.Unlock()
		return
	}
	if nextAt, ok := a.depRetryAt[name]; ok && time.Now().Before(nextAt) {
		a.mu.Unlock()
		slog.Debug(fmt.Sprintf("进程 %s 的依赖重试尚未到期，跳过", name))
		return
	}
	// 重试间隔沿用 restartInterval，但不小于 10 秒，避免依赖长期不可用时高频重试
	interval := time.Duration(p.Config().GetRestartInterval()) * time.Millisecond
	if interval < 10*time.Second {
		interval = 10 * time.Second
	}
	a.depRetryAt[name] = time.Now().Add(interval)
	a.restartTasks[name] = true
	a.mu.Unlock()

	slog.Info(fmt.Sprintf("进程 %s 此前因依赖启动失败，尝试重新启动", name))
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer a.markDone(name)

		select {
		case <-a.stopCh:
			return
		default:
		}

		if a.processManager.StartProcess(name) {
			slog.Info(fmt.Sprintf("进程 %s 启动成功（依赖已就绪）", name))
			a.mu.Lock()
			delete(a.depRetryAt, name)
			a.mu.Unlock()
		} else {
			slog.Debug(fmt.Sprintf("进程 %s 依赖仍未就绪，稍后再重试", name))
		}
	}()
}

// markDone 标记进程的重启任务已完成。
func (a *AutoRestarter) markDone(name string) {
	a.mu.Lock()
	delete(a.restartTasks, name)
	a.mu.Unlock()
	// 重启任务结束后立即再检查一次：若进程仍处于崩溃/不健康状态，
	// 可尽快安排下一次重试（仍受重启间隔节流），无需等待轮询周期
	a.notify()
}
