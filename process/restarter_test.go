package process

import (
	"testing"
	"time"

	"procctl/config"
)

// TestCrashTriggersRestartNotify 验证进程崩溃会立即触发已注册的重启检查通知
// （事件驱动，不依赖 10 秒轮询周期）。
func TestCrashTriggersRestartNotify(t *testing.T) {
	cmd, args := quickExitCommand("1")
	cfg := &config.ProcessConfig{Name: "exit1", Command: cmd, Args: args}
	pm := newTestManager(t, cfg)

	notified := make(chan struct{}, 1)
	pm.SetRestartNotify(func() {
		select {
		case notified <- struct{}{}:
		default:
		}
	})

	pm.StartProcess("exit1")
	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("crash should trigger restart notify immediately")
	}
}

// TestRestartNotifySchedulesPromptly 验证崩溃通知到达后，自动重启服务会
// 立即调度重启任务（重启计数随即递增），而非等待 10 秒轮询周期。
func TestRestartNotifySchedulesPromptly(t *testing.T) {
	cmd, args := quickExitCommand("1")
	cfg := &config.ProcessConfig{Name: "exit1", Command: cmd, Args: args}
	pm := newTestManager(t, cfg)

	a := NewAutoRestarter(pm)
	a.Start()
	defer a.Stop()

	pm.StartProcess("exit1")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p := pm.GetProcess("exit1"); p.GetRestartCount() >= 1 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("restart should be scheduled promptly after crash notification")
}
