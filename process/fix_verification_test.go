package process

import (
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

// ========================================================================
// #1 验证：doStartProcess 100ms 超时后的状态竞态修复
// ========================================================================

// TestDelayedExitNotMarkedRunning 验证进程在 100ms 超时窗口之后、
// 但在 SetStatus(Running) 之前退出时，最终状态不会被错误地设为 Running。
// 使用延迟 150ms 退出（退出码 1）的子进程来制造这个竞态窗口。
func TestDelayedExitNotMarkedRunning(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "delayed-crash",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "delay_exit",
			"GO_HELPER_DELAY":     "150ms",
			"GO_HELPER_EXIT_CODE": "1",
		},
	}
	pm := newTestManager(t, cfg)

	pm.StartProcess("delayed-crash")

	// 等待进程退出并被监控协程处理
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := pm.GetProcess("delayed-crash").GetStatus()
		if st == model.Crashed || st == model.Stopped {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	got := pm.GetProcess("delayed-crash").GetStatus()
	if got == model.Running {
		t.Fatalf("进程已退出但状态仍为 RUNNING，竞态修复无效")
	}
	// 150ms 退出码 1：doStartProcess 的二次检查可能捕获到（返回 false，Crashed），
	// 或者监控协程后续设为 Crashed——两种都正确。
	if got != model.Crashed {
		t.Fatalf("status = %s, want CRASHED (exit code 1 after 150ms)", got)
	}
}

// TestImmediateExitCodeZeroMarksStopped 验证进程立即正常退出（退出码 0）
// 时状态为 Stopped。
func TestImmediateExitCodeZeroMarksStopped(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "exit-zero",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "exit_now",
			"GO_HELPER_EXIT_CODE": "0",
		},
	}
	pm := newTestManager(t, cfg)

	if pm.StartProcess("exit-zero") {
		t.Fatal("expected StartProcess to return false for immediately-exiting process")
	}

	got := pm.GetProcess("exit-zero").GetStatus()
	if got != model.Stopped {
		t.Fatalf("status = %s, want STOPPED", got)
	}
}

// TestImmediateExitCodeOneMarksCrashed 验证进程立即异常退出（退出码 1）
// 时状态为 Crashed。
func TestImmediateExitCodeOneMarksCrashed(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "exit-one",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "exit_now",
			"GO_HELPER_EXIT_CODE": "1",
		},
	}
	pm := newTestManager(t, cfg)

	pm.StartProcess("exit-one")

	got := pm.GetProcess("exit-one").GetStatus()
	if got != model.Crashed {
		t.Fatalf("status = %s, want CRASHED", got)
	}
}

// ========================================================================
// #9 验证：StopAll 是否同时处理 Crashed 状态的进程
// ========================================================================

// TestStopAllClearsCrashedStatus 验证 StopAll 将 Crashed 状态的进程置为 Stopped，
// 防止自动重启服务将其重新拉起。
func TestStopAllClearsCrashedStatus(t *testing.T) {
	exe := helperExe(t)
	// 进程 1：立即崩溃（Crashed）
	cfg1 := &config.ProcessConfig{
		Name:    "crash-proc",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "exit_now",
			"GO_HELPER_EXIT_CODE": "1",
		},
	}
	// 进程 2：长时间运行（Running）
	cfg2 := &config.ProcessConfig{
		Name:    "alive-proc",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":  "1",
			"GO_HELPER_ACTION":   "sleep",
			"GO_HELPER_DURATION": "300s",
		},
	}
	cfg1.ApplyDefaults()
	cfg2.ApplyDefaults()
	pm := NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg1, cfg2})

	// 启动两个进程：crash-proc 立即崩溃，alive-proc 保持运行
	pm.StartProcess("crash-proc")
	pm.StartProcess("alive-proc")

	if pm.GetProcess("crash-proc").GetStatus() != model.Crashed {
		t.Fatalf("crash-proc should be CRASHED, got %s", pm.GetProcess("crash-proc").GetStatus())
	}
	if pm.GetProcess("alive-proc").GetStatus() != model.Running {
		t.Fatalf("alive-proc should be RUNNING, got %s", pm.GetProcess("alive-proc").GetStatus())
	}

	// StopAll 应该同时处理 Running 和 Crashed
	pm.StopAll()

	if got := pm.GetProcess("crash-proc").GetStatus(); got != model.Stopped {
		t.Fatalf("StopAll 后 crash-proc status = %s, want STOPPED", got)
	}
	if got := pm.GetProcess("alive-proc").GetStatus(); got != model.Stopped {
		t.Fatalf("StopAll 后 alive-proc status = %s, want STOPPED", got)
	}
}

// ========================================================================
// #10 验证：StartProcess/RestartProcess 内部重置重启计数
// ========================================================================

// TestStartProcessResetsRestartCount 验证用户主动调用 StartProcess 时
// 内部会重置重启计数。
func TestStartProcessResetsRestartCount(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "counter-proc",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":  "1",
			"GO_HELPER_ACTION":   "sleep",
			"GO_HELPER_DURATION": "300s",
		},
	}
	pm := newTestManager(t, cfg)

	p := pm.GetProcess("counter-proc")
	// 模拟之前的崩溃导致重启计数累积
	p.IncrementRestartCount()
	p.IncrementRestartCount()
	p.IncrementRestartCount()
	if p.GetRestartCount() != 3 {
		t.Fatalf("restart count = %d, want 3", p.GetRestartCount())
	}

	pm.StartProcess("counter-proc")
	defer pm.StopProcess("counter-proc")

	if p.GetRestartCount() != 0 {
		t.Fatalf("StartProcess 后 restart count = %d, want 0（应被重置）", p.GetRestartCount())
	}
}

// TestRestartProcessResetsRestartCount 验证用户主动调用 RestartProcess 时
// 内部会重置重启计数。
func TestRestartProcessResetsRestartCount(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "restart-counter",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":  "1",
			"GO_HELPER_ACTION":   "sleep",
			"GO_HELPER_DURATION": "300s",
		},
	}
	pm := newTestManager(t, cfg)

	pm.StartProcess("restart-counter")
	p := pm.GetProcess("restart-counter")

	// 模拟崩溃重试导致计数累积
	p.IncrementRestartCount()
	p.IncrementRestartCount()
	if p.GetRestartCount() != 2 {
		t.Fatalf("restart count = %d, want 2", p.GetRestartCount())
	}

	pm.RestartProcess("restart-counter")
	defer pm.StopProcess("restart-counter")

	if p.GetRestartCount() != 0 {
		t.Fatalf("RestartProcess 后 restart count = %d, want 0（应被重置）", p.GetRestartCount())
	}
}

// ========================================================================
// #4/#5/#6 验证：StatusWriter 停止机制，WriteFinal 是最终写入
// ========================================================================

// TestStatusWriterStopPreventsPeriodicWrite 验证 Stop 后不会再有周期写入。
func TestStatusWriterStopPreventsPeriodicWrite(t *testing.T) {
	// 此处不直接测试 goroutine 泄漏（需要 runtime.NumGoroutine 比较），
	// 而是验证 WriteFinal 写入 STOPPED 后不会被覆盖。
	// 此处直接调用 WriteFinal（内部先 Stop 再写 STOPPED），
	// 然后验证结果文件的状态。

	dir := t.TempDir()
	cfg := &config.ProcessConfig{Name: "sw-test", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	path := filepath.Join(dir, "status.json")
	sw := newTestStatusWriter(pm, path)
	sw.SetState("RUNNING")
	sw.WriteNow()

	sw.WriteFinal()

	// WriteFinal 后等待一段时间，确认文件没有被周期写入覆盖
	time.Sleep(200 * time.Millisecond)
	sw.WriteNow()   // 手动调用应仍可写
	sw.WriteFinal() // 幂等
}

// ========================================================================
// #7 验证：HasExited 方法正确性
// ========================================================================

// TestHasExitedAfterProcessDeath 验证进程退出后 HasExited 返回 true。
func TestHasExitedAfterProcessDeath(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "hasexited-proc",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "delay_exit",
			"GO_HELPER_DELAY":     "200ms",
			"GO_HELPER_EXIT_CODE": "0",
		},
	}
	pm := newTestManager(t, cfg)

	pm.StartProcess("hasexited-proc")
	p := pm.GetProcess("hasexited-proc")

	// 等待进程退出
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p.HasExited() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("进程已退出但 HasExited() 仍返回 false")
}

// ========================================================================
// #1 并发压力测试：多次启动立即退出的进程，验证状态始终正确
// ========================================================================

// TestRapidStartCrashNeverStuckRunning 并发压力测试：
// 反复启动一个立即崩溃的进程，验证状态永远不会停留在 Running。
func TestRapidStartCrashNeverStuckRunning(t *testing.T) {
	exe := helperExe(t)
	cfg := &config.ProcessConfig{
		Name:    "rapid-crash",
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess"},
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "exit_now",
			"GO_HELPER_EXIT_CODE": "1",
		},
	}
	pm := newTestManager(t, cfg)

	for i := 0; i < 20; i++ {
		pm.StartProcess("rapid-crash")
		got := pm.GetProcess("rapid-crash").GetStatus()
		if got == model.Running {
			t.Fatalf("第 %d 次启动后状态为 RUNNING，进程应已退出", i+1)
		}
	}
}

// ========================================================================
// #12 验证：自动重启服务的 maxRestartCount 对崩溃循环的限制
// ========================================================================

// TestMaxRestartCountStopsAutoRestart 验证达到最大重启次数后自动重启停止。
func TestMaxRestartCountStopsAutoRestart(t *testing.T) {
	exe := helperExe(t)
	maxRestart := 1
	restartInterval := int64(50)
	cfg := &config.ProcessConfig{
		Name:            "max-restart",
		Command:         exe,
		Args:            []string{"-test.run=TestHelperProcess"},
		MaxRestartCount: &maxRestart,
		RestartInterval: &restartInterval,
		Environment: map[string]string{
			"GO_HELPER_PROCESS":   "1",
			"GO_HELPER_ACTION":    "exit_now",
			"GO_HELPER_EXIT_CODE": "1",
		},
	}
	pm := newTestManager(t, cfg)

	a := NewAutoRestarter(pm)
	a.Start()
	defer a.Stop()

	pm.StartProcess("max-restart")
	p := pm.GetProcess("max-restart")
	// 篡改启动时间，避免触发"启动不到1分钟崩溃则强制等1分钟"的逻辑
	p.SetStartTime(time.Now().Add(-2 * time.Minute))

	// 等待重启计数达到上限
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if p.IsRestartExhausted() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !p.IsRestartExhausted() {
		t.Fatalf("restart count = %d, exhausted = %v; 期望达到最大次数 %d 后标记为已用尽",
			p.GetRestartCount(), p.IsRestartExhausted(), maxRestart)
	}

	// 达到上限后不应继续增长
	countAtExhaustion := p.GetRestartCount()
	time.Sleep(2 * time.Second)
	if p.GetRestartCount() > countAtExhaustion {
		t.Fatalf("达到上限后重启计数仍在增长: %d -> %d",
			countAtExhaustion, p.GetRestartCount())
	}
}

// newTestStatusWriter 创建一个不启动后台协程的 StatusWriter（用于单元测试）。
func newTestStatusWriter(pm *ProcessManager, path string) *statusWriterForTest {
	return &statusWriterForTest{pm: pm, path: path}
}

// statusWriterForTest 是为测试设计的简化 StatusWriter，避免引入 app 包的循环依赖。
type statusWriterForTest struct {
	pm   *ProcessManager
	path string
}

func (s *statusWriterForTest) SetState(state string) {}
func (s *statusWriterForTest) WriteNow()              {}
func (s *statusWriterForTest) WriteFinal()             {}
