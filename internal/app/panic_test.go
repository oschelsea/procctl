package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
	"procctl/process"
)

// newRunningTestRuntime 构造一个已拉起单个受管进程（无健康检查，启动即 RUNNING）的运行期。
func newRunningTestRuntime(t *testing.T, name string) (*ControllerRuntime, int) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := config.ProcessSpec{
		Name:      name,
		Enabled:   true,
		AutoStart: true,
		Exec: config.ExecSpec{
			Command:     executable,
			Args:        []string{"-test.run=TestStartupHelperProcess"},
			WorkingDir:  t.TempDir(),
			Environment: map[string]string{"GO_APP_STARTUP_HELPER": "1"},
		},
		Restart: config.RestartSpec{
			Policy:       config.RestartNever,
			InitialDelay: time.Second,
			MaxDelay:     time.Minute,
			Multiplier:   2,
		},
		Health:   config.HealthSpec{Type: config.HealthDisabled},
		Shutdown: config.ShutdownSpec{Timeout: 100 * time.Millisecond},
	}
	controller, err := process.NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	startCtx, cancelStart := context.WithCancel(context.Background())
	rt := &ControllerRuntime{
		controller:   controller,
		sw:           NewStatusWriter(controller, filepath.Join(t.TempDir(), StatusFileName), "test.yml"),
		startBegan:   make(chan struct{}),
		startDone:    make(chan struct{}),
		startCtx:     startCtx,
		cancelStart:  cancelStart,
		reportStopCh: make(chan struct{}),
		shutdownCh:   make(chan string, 2),
	}
	// 无论测试如何结束都回收受管进程（DoShutdown 幂等）。
	t.Cleanup(rt.DoShutdown)

	rt.StartProcesses()
	snapshot, _ := controller.Snapshot(name)
	if snapshot.Phase != process.PhaseRunning || snapshot.PID <= 0 {
		t.Fatalf("managed process did not reach RUNNING: %+v", snapshot)
	}
	return rt, snapshot.PID
}

// runWithPanicGuard 复现 start() 的兜底结构：主流程 panic 后由 abortOnPanic 决定退出码。
func runWithPanicGuard(rt *ControllerRuntime, body func()) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = abortOnPanic("测试主流程", r, rt)
		}
	}()
	body()
	return 0
}

// 主流程 panic 时必须以非零退出码结束，并且先停止受管进程。
// 否则外部管理器（systemd Restart=on-failure）不会重新拉起控制器，受管进程也会成为孤儿。
func TestAbortOnPanicStopsManagedProcessesAndFailsExitCode(t *testing.T) {
	rt, pid := newRunningTestRuntime(t, "panic-victim")

	code := runWithPanicGuard(rt, func() { panic("boom") })

	if code == 0 {
		t.Fatal("exit code after a main-flow panic must be non-zero")
	}
	snapshot, _ := rt.controller.Snapshot("panic-victim")
	if snapshot.Phase != process.PhaseStopped || snapshot.PID > 0 {
		t.Fatalf("managed process was not stopped after main-flow panic: %+v", snapshot)
	}
	if model.IsPidAlive(pid) {
		t.Fatalf("managed process %d is still alive after main-flow panic", pid)
	}
}

// 运行期资源创建完成之前发生的 panic 没有可关闭的对象，同样必须返回非零退出码。
func TestAbortOnPanicWithoutRuntimeFailsExitCode(t *testing.T) {
	if code := runWithPanicGuard(nil, func() { panic("early") }); code == 0 {
		t.Fatal("exit code after an early panic must be non-zero")
	}
}

// 未发生 panic 时兜底逻辑不介入，也不会触发关闭。
func TestPanicGuardLeavesNormalFlowAlone(t *testing.T) {
	rt, pid := newRunningTestRuntime(t, "no-panic")
	if code := runWithPanicGuard(rt, func() {}); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !model.IsPidAlive(pid) {
		t.Fatal("managed process was stopped although the main flow did not panic")
	}
}
