package process

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
)

type failOnceRunner struct {
	base  ProcessRunner
	calls atomic.Int32
}

func (r *failOnceRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	if r.calls.Add(1) == 1 {
		return nil, errors.New("transient start failure")
	}
	return r.base.Start(spec, generation)
}

func (r *failOnceRunner) Terminate(ctx context.Context, spec config.ProcessSpec, handle *ProcessHandle) error {
	return r.base.Terminate(ctx, spec, handle)
}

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

func TestControllerWaitsForInitialStartRetryBeforeStartingDependent(t *testing.T) {
	dependency := supervisorTestSpec(t, "retry-database", "sleep")
	dependency.Restart.InitialDelay = 10 * time.Millisecond
	dependency.Restart.MaxDelay = 10 * time.Millisecond
	dependency.Restart.Jitter = 0
	service := supervisorTestSpec(t, "retry-service", "sleep")
	service.Dependencies = []string{dependency.Name}

	controller, err := NewController([]config.ProcessSpec{service, dependency}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := controller.supervisors[dependency.Name].Close(ctx); err != nil {
		t.Fatal(err)
	}
	controller.supervisors[dependency.Name] = NewProcessSupervisor(
		dependency,
		&failOnceRunner{base: NewOSProcessRunner()},
		nil,
		nil,
	)

	for _, result := range controller.StartAll(ctx) {
		if result.Err != nil {
			t.Fatalf("start %s: %v", result.Name, result.Err)
		}
	}
	for _, name := range []string{dependency.Name, service.Name} {
		snapshot, _ := controller.Snapshot(name)
		if !snapshot.Ready() {
			t.Fatalf("%s not ready after retry: %+v", name, snapshot)
		}
	}
	for _, result := range controller.Shutdown(ctx) {
		if result.Err != nil {
			t.Fatalf("shutdown %s: %v", result.Name, result.Err)
		}
	}
}

func TestControllerSerializesStartProcessAndStopAll(t *testing.T) {
	dependency := supervisorTestSpec(t, "serial-dependency", "sleep")
	dependency.Restart.Policy = config.RestartNever
	// 阈值足够大：依赖在测试期间始终停留在 STARTING（未就绪也未判定为不健康），
	// 使 StartProcess 持续占用操作门，直到 startCtx 被取消。
	dependency.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     0,
		Interval:         20 * time.Millisecond,
		Timeout:          10 * time.Millisecond,
		FailureThreshold: 100000,
	}
	service := supervisorTestSpec(t, "serial-service", "sleep")
	service.Dependencies = []string{dependency.Name}
	controller, err := NewController([]config.ProcessSpec{service, dependency}, nil)
	if err != nil {
		t.Fatal(err)
	}

	startCtx, cancelStart := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() { startDone <- controller.StartProcess(startCtx, service.Name) }()
	waitSnapshot(t, controller.supervisors[dependency.Name], 3*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.PID > 0 && snapshot.Phase == PhaseStarting && snapshot.LastError != ""
	})

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStop()
	stopDone := make(chan []ProcessOperationResult, 1)
	go func() { stopDone <- controller.StopAll(stopCtx) }()
	select {
	case results := <-stopDone:
		t.Fatalf("stop-all bypassed active start operation: %+v", results)
	case <-time.After(200 * time.Millisecond):
	}

	cancelStart()
	if err := <-startDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("start result = %v, want context canceled", err)
	}
	for _, result := range <-stopDone {
		if result.Err != nil {
			t.Fatalf("stop %s: %v", result.Name, result.Err)
		}
	}
	snapshot, _ := controller.Snapshot(service.Name)
	if snapshot.Phase != PhaseStopped && snapshot.Phase != PhaseFailed {
		t.Fatalf("dependent state did not converge: %+v", snapshot)
	}
	for _, result := range controller.Shutdown(stopCtx) {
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

func TestControllerWaitReadyBackoffGraceAcrossCrashLoop(t *testing.T) {
	spec := supervisorTestSpec(t, "rapid-crash-loop", "exit_now")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     time.Hour,
		Interval:         time.Hour,
		Timeout:          time.Second,
		FailureThreshold: 1,
	}
	spec.Restart.MaxAttempts = -1
	spec.Restart.InitialDelay = 20 * time.Millisecond
	spec.Restart.MaxDelay = 30 * time.Millisecond
	spec.Restart.Jitter = 0
	controller, err := NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		_ = controller.Shutdown(shutCtx)
	}()
	controller.waitReadyBackoff = 250 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := controller.StartProcess(ctx, spec.Name); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := controller.waitReady(ctx, spec.Name); err == nil {
		t.Fatal("expected crash loop backoff grace timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waitReady hung too long across rapid crash loop: %s", elapsed)
	}
}

func TestControllerShutdownDoesNotReturnEmptyNameResults(t *testing.T) {
	a := supervisorTestSpec(t, "a", "sleep")
	b := supervisorTestSpec(t, "b", "sleep")
	controller, err := NewController([]config.ProcessSpec{a, b}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	results := controller.Shutdown(ctx)
	for _, r := range results {
		if r.Name == "" {
			t.Fatalf("Shutdown returned empty-name result: %+v", r)
		}
	}
}

func TestControllerRestartDiamondDependency(t *testing.T) {
	base := supervisorTestSpec(t, "base", "sleep")
	left := supervisorTestSpec(t, "left", "sleep")
	left.Dependencies = []string{"base"}
	right := supervisorTestSpec(t, "right", "sleep")
	right.Dependencies = []string{"base"}
	top := supervisorTestSpec(t, "top", "sleep")
	top.Dependencies = []string{"left", "right"}

	controller, err := NewController([]config.ProcessSpec{top, left, right, base}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := controller.RestartProcess(ctx, "top"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"base", "left", "right", "top"} {
		snap, ok := controller.Snapshot(name)
		if !ok || !snap.Ready() {
			t.Fatalf("%s not ready: %+v", name, snap)
		}
	}
	_ = controller.Shutdown(ctx)
}

// never 策略的进程健康检查达到失败阈值后保持 RUNNING/UNHEALTHY，不会被重启也不会进入 FAILED。
// 启动编排必须就此收敛并让下游失败，而不是无限等待（StartAll 的 ctx 没有超时）。
func TestControllerStartAllConvergesWhenNeverPolicyProcessUnhealthy(t *testing.T) {
	dependency := supervisorTestSpec(t, "never-unhealthy", "sleep")
	dependency.Restart.Policy = config.RestartNever
	dependency.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     0,
		Interval:         20 * time.Millisecond,
		Timeout:          10 * time.Millisecond,
		FailureThreshold: 1,
	}
	service := supervisorTestSpec(t, "never-unhealthy-dependent", "sleep")
	service.Dependencies = []string{dependency.Name}
	controller, err := NewController([]config.ProcessSpec{service, dependency}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutCancel()
		_ = controller.Shutdown(shutCtx)
	}()

	done := make(chan []ProcessOperationResult, 1)
	go func() { done <- controller.StartAll(context.Background()) }()
	var results []ProcessOperationResult
	select {
	case results = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("StartAll did not converge for a never-policy process that stays unhealthy")
	}
	resultByName := make(map[string]error, len(results))
	for _, result := range results {
		resultByName[result.Name] = result.Err
	}
	if resultByName[dependency.Name] == nil || resultByName[service.Name] == nil {
		t.Fatalf("unhealthy dependency must fail itself and its dependents: %+v", results)
	}
	// 进程本身不应被杀死：never 策略只报告不健康并继续探测。
	snapshot, _ := controller.Snapshot(dependency.Name)
	if snapshot.Phase != PhaseRunning || snapshot.Health != HealthUnhealthy || snapshot.PID <= 0 {
		t.Fatalf("never-policy process should stay running and unhealthy: %+v", snapshot)
	}
	if dependent, _ := controller.Snapshot(service.Name); dependent.Generation != 0 || dependent.Phase != PhaseFailed {
		t.Fatalf("dependent was started despite unhealthy dependency: %+v", dependent)
	}
}
