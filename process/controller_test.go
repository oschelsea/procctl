package process

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
)

func TestControllerStartAllBlocksDependentsAfterDependencyFailure(t *testing.T) {
	dependency := supervisorTestSpec(t, "database", "sleep")
	dependency.Exec.Command = filepath.Join(t.TempDir(), "missing-executable")
	dependency.Restart.Policy = config.RestartNever
	service := supervisorTestSpec(t, "service", "sleep")
	service.Dependencies = []string{"database"}

	controller, err := NewController([]config.ProcessSpec{service, dependency}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	results := controller.StartAll(ctx)
	if len(results) != 2 {
		t.Fatalf("results len = %d, want one result per process: %+v", len(results), results)
	}
	resultByName := make(map[string]error, len(results))
	for _, result := range results {
		resultByName[result.Name] = result.Err
	}
	if resultByName["database"] == nil || resultByName["service"] == nil {
		t.Fatalf("dependency failure was not propagated: %+v", results)
	}
	snapshot, _ := controller.Snapshot("service")
	if snapshot.Generation != 0 || snapshot.Phase != PhaseFailed || snapshot.PID > 0 {
		t.Fatalf("dependent process was started despite failed dependency: %+v", snapshot)
	}
	_ = controller.Shutdown(ctx)
}

func TestControllerStartsDependencyDAGAndShutsDown(t *testing.T) {
	dependency := supervisorTestSpec(t, "database", "sleep")
	service := supervisorTestSpec(t, "service", "sleep")
	service.Dependencies = []string{"database"}
	controller, err := NewController([]config.ProcessSpec{service, dependency}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	results := controller.StartAll(ctx)
	for _, result := range results {
		if result.Err != nil {
			t.Fatalf("start %s: %v", result.Name, result.Err)
		}
	}
	for _, name := range []string{"database", "service"} {
		snapshot, _ := controller.Snapshot(name)
		if !snapshot.Ready() {
			t.Fatalf("%s not ready: %+v", name, snapshot)
		}
	}
	for _, result := range controller.Shutdown(ctx) {
		if result.Err != nil {
			t.Fatalf("shutdown %s: %v", result.Name, result.Err)
		}
	}
}

func TestControllerStartupCancellationDoesNotRaceShutdown(t *testing.T) {
	spec := supervisorTestSpec(t, "never-ready", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     0,
		Interval:         50 * time.Millisecond,
		Timeout:          20 * time.Millisecond,
		FailureThreshold: 1000,
	}
	controller, err := NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	startCtx, cancelStart := context.WithCancel(context.Background())
	startDone := make(chan []ProcessOperationResult, 1)
	go func() { startDone <- controller.StartAll(startCtx) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snapshot, _ := controller.Snapshot(spec.Name)
		if snapshot.Phase == PhaseStarting && snapshot.PID > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancelStart()
	results := <-startDone
	if len(results) != 1 || !errors.Is(results[0].Err, context.Canceled) {
		t.Fatalf("startup cancellation result: %+v", results)
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	for _, result := range controller.Shutdown(shutdownCtx) {
		if result.Err != nil {
			t.Fatalf("shutdown after canceled startup: %v", result.Err)
		}
	}
}

func TestSupervisorSpecDoesNotExposeMutableRuntimeConfig(t *testing.T) {
	spec := supervisorTestSpec(t, "immutable", "sleep")
	spec.Dependencies = []string{"one"}
	spec.Exec.Args = []string{"arg"}
	spec.Exec.Environment = map[string]string{"A": "1"}
	s := NewProcessSupervisor(spec, nil, nil, nil)
	first := s.Spec()
	first.Dependencies[0] = "changed"
	first.Exec.Args[0] = "changed"
	first.Exec.Environment["A"] = "changed"
	second := s.Spec()
	if second.Dependencies[0] != "one" || second.Exec.Args[0] != "arg" || second.Exec.Environment["A"] != "1" {
		t.Fatalf("runtime config was mutated through Spec(): %+v", second)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestControllerTopologyUsesPriorityAsStableTieBreaker(t *testing.T) {
	low := supervisorTestSpec(t, "low", "sleep")
	low.Priority = 20
	high := supervisorTestSpec(t, "high", "sleep")
	high.Priority = 10
	dependent := supervisorTestSpec(t, "dependent", "sleep")
	dependent.Priority = 1
	dependent.Dependencies = []string{"low", "high"}
	controller, err := NewController([]config.ProcessSpec{low, dependent, high}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"high", "low", "dependent"}
	for i := range want {
		if controller.topo[i] != want[i] {
			t.Fatalf("topology = %v, want %v", controller.topo, want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = controller.Shutdown(ctx)
}

func TestControllerWaitReadyFailsAfterBackoffGrace(t *testing.T) {
	spec := supervisorTestSpec(t, "crash-loop", "delay_exit")
	spec.Exec.Environment["GO_HELPER_DELAY"] = "500ms"
	spec.Exec.Environment["GO_HELPER_EXIT_CODE"] = "1"
	// 启用健康检查：STARTING 阶段不会直接进入 RUNNING（beginStart 在
	// HealthDisabled 时直接置 RUNNING，会导致 waitReady 误判就绪）
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     time.Hour, // 不触发实际探测
		Interval:         time.Hour,
		Timeout:          time.Second,
		FailureThreshold: 1,
	}
	spec.Restart.MaxAttempts = -1 // 无限重试：永不进入 FAILED
	spec.Restart.InitialDelay = time.Second
	spec.Restart.MaxDelay = time.Second
	controller, err := NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	controller.waitReadyBackoff = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := controller.StartProcess(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err = controller.waitReady(ctx, spec.Name)
	if err == nil {
		t.Fatal("expected backoff grace error")
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("waitReady returned after %s, want ~%s", elapsed, controller.waitReadyBackoff)
	}
	for _, result := range controller.Shutdown(ctx) {
		if result.Err != nil {
			t.Fatalf("shutdown: %v", result.Err)
		}
	}
}
