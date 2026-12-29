package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/internal/localrpc"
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

// 关闭一开始就会停止 RPC，外部命令只能从状态文件得知控制器正在关闭；不能等到下一次定时写入才更新。
func TestShutdownPublishesStoppingStateImmediately(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	// 关闭命令与受管进程一样长驻不退，停止要用满 shutdown.timeout。
	writeFile(t, configPath, fmt.Sprintf(`version: 2
processes:
  - name: slow
    exec: {command: '%[1]s', args: ['-test.run=TestStartupHelperProcess'], environment: {GO_APP_STARTUP_HELPER: '1'}}
    restart: {policy: never}
    health: {type: disabled}
    shutdown: {command: '%[1]s', args: ['-test.run=TestStartupHelperProcess'], timeout: 1500ms}
`, executable))
	rt, err := NewControllerRuntime(configPath, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.DoShutdown)
	if err := rt.StartRPC(dir); err != nil {
		t.Fatal(err)
	}
	rt.StartProcesses()
	done := make(chan struct{})
	go func() { defer close(done); rt.DoShutdown() }()
	for {
		// RPC 一旦不可用，状态文件必须已经是 STOPPING（或已经关闭完毕）。
		if _, err := callRPC(t, dir, localrpc.Request{Method: "ping"}); err != nil {
			break
		}
	}
	select {
	case <-done:
		t.Fatal("shutdown finished before the state could be observed")
	default:
	}
	if status := ReadControllerStatus(dir); status == nil || status.State != "STOPPING" || status.ControllerPid != os.Getpid() {
		t.Errorf("status while stopping = %+v", status)
	}
	<-done
	if status := ReadControllerStatus(dir); status == nil || status.State != "STOPPED" {
		t.Errorf("final status = %+v", status)
	}
}

// shutdown.timeout 达到关闭总预算时，该进程在关闭控制器时得不到配置的时长，加载时要指出来。
func TestLoadConfigWarnsAboutShutdownBudget(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(previous)
	path := filepath.Join(t.TempDir(), "processes.yml")
	for timeout, warned := range map[string]bool{"119s": false, "2m": true} {
		logged.Reset()
		writeFile(t, path, "version: 2\nprocesses:\n  - name: slow-db\n    exec: {command: server}\n    shutdown: {timeout: "+timeout+"}\n")
		if _, err := LoadConfig(path); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(logged.String(), "slow-db"); got != warned {
			t.Errorf("timeout %s: log = %q", timeout, logged.String())
		}
	}
}
