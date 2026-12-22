package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

func TestStartupHelperProcess(t *testing.T) {
	if os.Getenv("GO_APP_STARTUP_HELPER") != "1" {
		return
	}
	time.Sleep(300 * time.Second)
}

// 守护模式下主流程同步阻塞在 StartProcesses，只有它返回后才会读取关闭请求。
// RequestShutdown（信号与 RPC shutdown 的共同入口）必须取消启动编排，
// 否则关闭要等到当前依赖层全部就绪或失败才开始。
func TestRequestShutdownCancelsStartupOrchestration(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := config.ProcessSpec{
		Name:      "slow-to-become-ready",
		Enabled:   true,
		AutoStart: true,
		Exec: config.ExecSpec{
			Command:     executable,
			Args:        []string{"-test.run=TestStartupHelperProcess"},
			WorkingDir:  t.TempDir(),
			Environment: map[string]string{"GO_APP_STARTUP_HELPER": "1"},
		},
		Restart: config.RestartSpec{
			Policy:       config.RestartOnFailure,
			MaxAttempts:  -1,
			InitialDelay: time.Second,
			MaxDelay:     time.Minute,
			Multiplier:   2,
		},
		// 健康检查在测试期间不会通过，也不会达到失败阈值：进程一直停留在 STARTING。
		Health: config.HealthSpec{
			Type:             config.HealthTCP,
			Address:          "127.0.0.1:1",
			InitialDelay:     time.Hour,
			Interval:         time.Hour,
			Timeout:          time.Second,
			FailureThreshold: 1,
		},
		Shutdown: config.ShutdownSpec{Timeout: 100 * time.Millisecond},
	}
	controller, err := process.NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	startCtx, cancelStart := context.WithCancel(context.Background())
	sw := NewStatusWriter(controller, filepath.Join(t.TempDir(), StatusFileName), "test.yml")
	rt := &ControllerRuntime{
		controller:   controller,
		sw:           sw,
		startBegan:   make(chan struct{}),
		startDone:    make(chan struct{}),
		startCtx:     startCtx,
		cancelStart:  cancelStart,
		reportStopCh: make(chan struct{}),
		shutdownCh:   make(chan string, 2),
	}

	startReturned := make(chan struct{})
	go func() {
		defer close(startReturned)
		rt.StartProcesses()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		snapshot, _ := controller.Snapshot(spec.Name)
		if snapshot.Phase == process.PhaseStarting && snapshot.PID > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("process did not reach STARTING: %+v", snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-startReturned:
		t.Fatal("StartProcesses returned before the process became ready")
	case <-time.After(200 * time.Millisecond):
	}

	rt.RequestShutdown("test")
	select {
	case <-startReturned:
	case <-time.After(2 * time.Second):
		t.Fatal("startup orchestration kept blocking after shutdown was requested")
	}
	select {
	case reason := <-rt.ShutdownRequests():
		if reason != "test" {
			t.Fatalf("shutdown reason = %q", reason)
		}
	default:
		t.Fatal("shutdown request was not delivered")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		rt.DoShutdown()
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("DoShutdown did not complete")
	}
	if snapshot, _ := controller.Snapshot(spec.Name); snapshot.Phase != process.PhaseStopped || snapshot.PID > 0 {
		t.Fatalf("process was not stopped by shutdown: %+v", snapshot)
	}
}
