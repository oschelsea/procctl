package process

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

func supervisorTestSpec(t *testing.T, name, action string) config.ProcessSpec {
	t.Helper()
	return config.ProcessSpec{
		Name:      name,
		Enabled:   true,
		AutoStart: true,
		Exec: config.ExecSpec{
			Command:    helperExe(t),
			Args:       []string{"-test.run=TestHelperProcess"},
			WorkingDir: t.TempDir(),
			Environment: map[string]string{
				"GO_HELPER_PROCESS":   "1",
				"GO_HELPER_ACTION":    action,
				"GO_HELPER_DURATION":  "30s",
				"GO_HELPER_EXIT_CODE": "1",
			},
		},
		Restart: config.RestartSpec{
			Policy:       config.RestartOnFailure,
			MaxAttempts:  3,
			InitialDelay: 100 * time.Millisecond,
			MaxDelay:     300 * time.Millisecond,
			Multiplier:   2,
			ResetAfter:   time.Hour,
		},
		Health:   config.HealthSpec{Type: config.HealthDisabled},
		Shutdown: config.ShutdownSpec{Timeout: 100 * time.Millisecond},
	}
}

type controlledTerminateRunner struct {
	base          ProcessRunner
	entered       chan struct{}
	release       chan struct{}
	enterOnce     sync.Once
	err           error
	kill          bool
	ignoreContext bool
}

func (r *controlledTerminateRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	return r.base.Start(spec, generation)
}

func (r *controlledTerminateRunner) Terminate(ctx context.Context, spec config.ProcessSpec, handle *ProcessHandle) error {
	r.enterOnce.Do(func() { close(r.entered) })
	if r.ignoreContext {
		<-r.release
	} else {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.release:
		}
	}
	if r.kill {
		killProcessTree(newTreeMember(handle.PID))
	}
	return r.err
}

func TestSupervisorManualStopCancelsBackoff(t *testing.T) {
	spec := supervisorTestSpec(t, "cancel-backoff", "exit_now")
	s := NewProcessSupervisor(spec, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 5*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseBackoff
	})
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	snapshot := s.Snapshot()
	if snapshot.Phase != PhaseStopped || snapshot.DesiredState != DesiredDown || snapshot.PID > 0 {
		t.Fatalf("manual stop was overridden: %+v", snapshot)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

type generationProbe struct {
	started chan int
	release chan struct{}
	calls   atomic.Int32
}

func (p *generationProbe) Probe(ctx context.Context, spec config.HealthSpec) error {
	call := int(p.calls.Add(1))
	p.started <- call
	if call == 1 {
		<-p.release // 模拟无法立即响应 context 的旧探测。
		return errors.New("stale failure")
	}
	return nil
}

func TestSupervisorIgnoresStaleHealthResult(t *testing.T) {
	spec := supervisorTestSpec(t, "health-generation", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     10 * time.Millisecond,
		Interval:         time.Hour,
		Timeout:          time.Second,
		FailureThreshold: 1,
	}
	probe := &generationProbe{started: make(chan int, 4), release: make(chan struct{})}
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case call := <-probe.started:
		if call != 1 {
			t.Fatalf("first probe call = %d", call)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := s.Restart(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case call := <-probe.started:
		if call != 2 {
			t.Fatalf("second probe call = %d", call)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	waitSnapshot(t, s, 3*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Health == HealthHealthy && snapshot.Generation == 2
	})
	close(probe.release)
	time.Sleep(200 * time.Millisecond)
	snapshot := s.Snapshot()
	if snapshot.Generation != 2 || snapshot.Health != HealthHealthy || snapshot.Phase != PhaseRunning {
		t.Fatalf("stale probe changed current generation: %+v", snapshot)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorIgnoresCanceledHealthResultWhileStopping(t *testing.T) {
	spec := supervisorTestSpec(t, "health-stop-token", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		Interval:         time.Hour,
		Timeout:          time.Second,
		FailureThreshold: 1,
	}
	probe := &generationProbe{started: make(chan int, 4), release: make(chan struct{})}
	runner := &controlledTerminateRunner{
		base:    NewOSProcessRunner(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		kill:    true,
	}
	s := NewProcessSupervisor(spec, runner, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-probe.started
	restartDone := make(chan error, 1)
	go func() { restartDone <- s.Restart(ctx) }()
	select {
	case <-runner.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(probe.release)
	time.Sleep(100 * time.Millisecond)
	if snapshot := s.Snapshot(); snapshot.Phase != PhaseStopping || snapshot.Generation != 1 {
		t.Fatalf("canceled probe rewrote stopping state: %+v", snapshot)
	}
	close(runner.release)
	if err := <-restartDone; err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 3*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Generation == 2 && snapshot.Health == HealthHealthy
	})
	s.emit(processExitEvent{generation: 1, exit: ProcessExit{Code: 99, Err: errors.New("stale exit")}})
	time.Sleep(50 * time.Millisecond)
	if snapshot := s.Snapshot(); snapshot.Generation != 2 || snapshot.Phase != PhaseRunning {
		t.Fatalf("stale exit changed current generation: %+v", snapshot)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorStopConfirmationTimeout(t *testing.T) {
	spec := supervisorTestSpec(t, "stop-timeout", "sleep")
	spec.Shutdown.Timeout = 20 * time.Millisecond
	runner := &controlledTerminateRunner{
		base:          NewOSProcessRunner(),
		entered:       make(chan struct{}),
		release:       make(chan struct{}),
		kill:          true,
		ignoreContext: true,
	}
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	s := NewProcessSupervisor(spec, runner, nil, registry)
	s.terminateGrace = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx); err == nil {
		t.Fatal("expected stop confirmation timeout")
	}
	if snapshot := s.Snapshot(); snapshot.Phase != PhaseStopFailed || snapshot.PID <= 0 {
		t.Fatalf("stop timeout must preserve process ownership: %+v", snapshot)
	}
	if _, ok := registry.Get(spec.Name); !ok {
		t.Fatal("stop timeout removed PID registry ownership")
	}
	close(runner.release)
	waitSnapshot(t, s, 3*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseStopped && snapshot.PID <= 0
	})
	if _, ok := registry.Get(spec.Name); ok {
		t.Fatal("confirmed exit did not remove PID registry entry")
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorBackoffCapsOverflow(t *testing.T) {
	spec := supervisorTestSpec(t, "overflow-backoff", "sleep")
	spec.Exec.Command = filepath.Join(t.TempDir(), "missing")
	spec.Restart.InitialDelay = 10 * time.Millisecond
	spec.Restart.MaxDelay = 200 * time.Millisecond
	spec.Restart.Multiplier = math.MaxFloat64
	spec.Restart.Jitter = 0
	spec.Restart.MaxAttempts = 3
	s := NewProcessSupervisor(spec, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.Start(ctx); err == nil {
		t.Fatal("missing executable unexpectedly started")
	}
	snapshot := waitSnapshot(t, s, time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseBackoff && snapshot.RestartCount >= 2
	})
	remaining := time.Until(snapshot.NextRestartAt)
	if remaining < 100*time.Millisecond || remaining > 250*time.Millisecond {
		t.Fatalf("overflow backoff was not capped: remaining=%s snapshot=%+v", remaining, snapshot)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

type scriptedProbe struct{ results chan error }

func (p *scriptedProbe) Probe(ctx context.Context, spec config.HealthSpec) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-p.results:
		return err
	}
}

// 已经 HEALTHY 的实例在未达到 failureThreshold 前不因单次探测失败变为未就绪，
// 失败原因仍可从 lastError 看到。
func TestSupervisorKeepsHealthyOnTransientHealthFailure(t *testing.T) {
	spec := supervisorTestSpec(t, "transient-health", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		Interval:         10 * time.Millisecond,
		Timeout:          time.Second,
		FailureThreshold: 3,
	}
	probe := &scriptedProbe{results: make(chan error, 2)}
	probe.results <- nil
	probe.results <- errors.New("transient")
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// 第二次探测失败后 lastError 才会出现；此时健康状态必须仍是 HEALTHY。
	transient := waitSnapshot(t, s, 2*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.LastError == "transient"
	})
	if transient.Phase != PhaseRunning || transient.Health != HealthHealthy || !transient.Ready() {
		t.Fatalf("single probe failure below threshold changed readiness: %+v", transient)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 从未通过检查的实例在达到阈值前保持 UNKNOWN，首次成功后才变为 HEALTHY。
func TestSupervisorHealthStaysUnknownUntilFirstSuccess(t *testing.T) {
	spec := supervisorTestSpec(t, "first-success", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		Interval:         10 * time.Millisecond,
		Timeout:          5 * time.Second,
		FailureThreshold: 3,
	}
	probe := &scriptedProbe{results: make(chan error, 2)}
	probe.results <- errors.New("not listening")
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	pending := waitSnapshot(t, s, 2*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.LastError == "not listening"
	})
	if pending.Phase != PhaseStarting || pending.Health != HealthUnknown || pending.Ready() {
		t.Fatalf("instance that never passed a probe must stay STARTING/UNKNOWN: %+v", pending)
	}
	probe.results <- nil
	waitSnapshot(t, s, 2*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Ready() && snapshot.Health == HealthHealthy && snapshot.LastError == ""
	})
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 启动慢的实例：启动宽限期内探测失败不计入 failureThreshold，不会被判定为不健康而重启；
// 宽限期内一旦通过检查即就绪。这里阈值为 1，没有宽限期时第一次失败就会触发重启。
func TestSupervisorStartPeriodIgnoresFailuresBeforeFirstSuccess(t *testing.T) {
	spec := supervisorTestSpec(t, "slow-start", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		StartPeriod:      time.Minute,
		Interval:         10 * time.Millisecond,
		Timeout:          5 * time.Second,
		FailureThreshold: 1,
	}
	probe := &scriptedProbe{results: make(chan error, 8)}
	for i := 0; i < 5; i++ {
		probe.results <- errors.New("still booting")
	}
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// 五次失败全部被消费后实例仍是第一代、仍在启动中。
	deadline := time.Now().Add(3 * time.Second)
	for len(probe.results) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	booting := s.Snapshot()
	if booting.Phase != PhaseStarting || booting.Health != HealthUnknown || booting.Generation != 1 || booting.RestartCount != 0 {
		t.Fatalf("failures inside the start period must not count: %+v", booting)
	}
	if booting.LastError != "still booting" {
		t.Fatalf("the reason the instance is not ready yet should stay visible: %+v", booting)
	}
	probe.results <- nil
	ready := waitSnapshot(t, s, 2*time.Second, func(snapshot ProcessSnapshot) bool { return snapshot.Ready() })
	if ready.Generation != 1 || ready.PID != booting.PID {
		t.Fatalf("instance was restarted during its start period: %+v", ready)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 宽限期只保护“还没通过过检查”的实例：通过之后的失败照常按 failureThreshold 计数。
func TestSupervisorStartPeriodEndsAtFirstSuccess(t *testing.T) {
	spec := supervisorTestSpec(t, "start-period-ends", "sleep")
	spec.Restart.Policy = config.RestartNever
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		StartPeriod:      time.Minute,
		Interval:         10 * time.Millisecond,
		Timeout:          5 * time.Second,
		FailureThreshold: 1,
	}
	probe := &scriptedProbe{results: make(chan error, 2)}
	probe.results <- nil
	probe.results <- errors.New("went down")
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 2*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseRunning && snapshot.Health == HealthUnhealthy
	})
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 宽限期结束后仍未就绪的实例，从那时起按 failureThreshold 计数。
func TestSupervisorCountsFailuresAfterStartPeriodExpires(t *testing.T) {
	spec := supervisorTestSpec(t, "start-period-expired", "sleep")
	spec.Restart.Policy = config.RestartNever
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		StartPeriod:      300 * time.Millisecond,
		Interval:         20 * time.Millisecond,
		Timeout:          5 * time.Second,
		FailureThreshold: 2,
	}
	s := NewProcessSupervisor(spec, nil, alwaysFailingProbe{}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 3*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Health == HealthUnhealthy
	})
	if elapsed := time.Since(started); elapsed < 300*time.Millisecond {
		t.Fatalf("instance became UNHEALTHY after %s, inside its 300ms start period", elapsed)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

type alwaysFailingProbe struct{}

func (alwaysFailingProbe) Probe(context.Context, config.HealthSpec) error {
	return errors.New("not listening")
}

func TestSupervisorRestartNeverDoesNotKillUnhealthyProcess(t *testing.T) {
	spec := supervisorTestSpec(t, "never-kill-unhealthy", "sleep")
	spec.Restart.Policy = config.RestartNever
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		InitialDelay:     time.Millisecond,
		Interval:         10 * time.Millisecond,
		Timeout:          time.Second,
		FailureThreshold: 1,
	}
	probe := &scriptedProbe{results: make(chan error, 1)}
	probe.results <- errors.New("unhealthy")
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	unhealthy := waitSnapshot(t, s, 2*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseRunning && snapshot.Health == HealthUnhealthy
	})
	if unhealthy.PID <= 0 || !model.IsPidAlive(unhealthy.PID) {
		t.Fatalf("unhealthy process was terminated: %+v", unhealthy)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestProcessHandleWaitIsRepeatable(t *testing.T) {
	spec := supervisorTestSpec(t, "repeat-wait", "exit_now")
	handle, err := NewOSProcessRunner().Start(spec, 7)
	if err != nil {
		t.Fatal(err)
	}
	first := handle.Wait()
	second := handle.Wait()
	if first.Code != second.Code || (first.Err == nil) != (second.Err == nil) {
		t.Fatalf("Wait results differ: first=%+v second=%+v", first, second)
	}
}

func TestSupervisorStopsEntireProcessTree(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	spec := supervisorTestSpec(t, "process-tree", "spawn_child")
	spec.Restart.Policy = config.RestartNever
	spec.Exec.Environment["GO_HELPER_CHILD_PID_FILE"] = pidFile
	s := NewProcessSupervisor(spec, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			childPID, _ = strconv.Atoi(string(data))
			if childPID > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("child process PID was not reported")
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for model.IsPidAlive(childPID) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if model.IsPidAlive(childPID) {
		t.Fatalf("child process %d survived tree termination", childPID)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// unresponsiveProbe 模拟不监听 ctx 取消的探测实现：Probe 永久阻塞，
// 用于验证 H3 修复——关闭流程不应被不响应的探测 goroutine 阻塞。
type unresponsiveProbe struct {
	started chan struct{}
	once    sync.Once
	block   chan struct{}
	calls   atomic.Int32
}

func (p *unresponsiveProbe) Probe(ctx context.Context, spec config.HealthSpec) error {
	p.calls.Add(1)
	p.once.Do(func() { close(p.started) })
	<-p.block // 永不关闭：不监听 ctx，模拟探测实现未及时响应取消
	return errors.New("probe returned")
}

func TestSupervisorBoundsUnresponsiveProbeGoroutines(t *testing.T) {
	spec := supervisorTestSpec(t, "bounded-stuck-probe", "sleep")
	spec.Restart.Policy = config.RestartNever
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     time.Millisecond,
		Interval:         5 * time.Millisecond,
		Timeout:          10 * time.Millisecond,
		FailureThreshold: 100,
	}
	probe := &unresponsiveProbe{started: make(chan struct{}), block: make(chan struct{})}
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-probe.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	time.Sleep(250 * time.Millisecond)
	if calls := probe.calls.Load(); calls > 2 {
		t.Fatalf("unresponsive probe calls = %d, want at most 2", calls)
	}
	close(probe.block)
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorCloseUsesFreshForceKillBudget(t *testing.T) {
	spec := supervisorTestSpec(t, "close-fresh-force-budget", "sleep")
	spec.Shutdown.Timeout = time.Hour
	runner := &controlledTerminateRunner{
		base:    NewOSProcessRunner(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	s := NewProcessSupervisor(spec, runner, nil, nil)
	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := s.Start(startCtx); err != nil {
		t.Fatal(err)
	}
	pid := s.Snapshot().PID
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer closeCancel()
	if err := s.Close(closeCtx); err != nil {
		t.Fatalf("Close failed after force-kill fallback: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for model.IsPidAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if model.IsPidAlive(pid) {
		t.Fatalf("process %d survived Close fallback", pid)
	}
}

func TestSupervisorCloseNotBlockedByUnresponsiveProbe(t *testing.T) {
	spec := supervisorTestSpec(t, "stuck-probe", "sleep")
	spec.Health = config.HealthSpec{
		Type:             config.HealthTCP,
		Address:          "127.0.0.1:1",
		InitialDelay:     time.Millisecond,
		Interval:         time.Hour,
		Timeout:          time.Second,
		FailureThreshold: 1,
	}
	probe := &unresponsiveProbe{started: make(chan struct{}), block: make(chan struct{})}
	s := NewProcessSupervisor(spec, nil, probe, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-probe.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	start := time.Now()
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close blocked by unresponsive probe: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Close took %s, want fast completion despite unresponsive probe", elapsed)
	}
}

func TestSupervisorCloseForceKillsAfterStopFailure(t *testing.T) {
	spec := supervisorTestSpec(t, "close-force-kill", "sleep")
	runner := &controlledTerminateRunner{
		base:    NewOSProcessRunner(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		err:     errors.New("terminate failed"),
		kill:    false,
	}
	s := NewProcessSupervisor(spec, runner, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	pid := s.Snapshot().PID
	if pid <= 0 {
		t.Fatal("process not started")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- s.Stop(ctx) }()
	select {
	case <-runner.entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(runner.release)
	if err := <-stopDone; err == nil {
		t.Fatal("expected stop failure")
	}
	if snapshot := s.Snapshot(); snapshot.Phase != PhaseStopFailed {
		t.Fatalf("phase = %s, want STOP_FAILED", snapshot.Phase)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("Close should complete after force kill: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for model.IsPidAlive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if model.IsPidAlive(pid) {
		t.Fatalf("process %d still alive after Close force kill", pid)
	}
}

func TestQuoteCmdArg(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"plain", "\"plain\""},
		{"has space", "\"has space\""},
		{"a&b", "\"a&b\""},
		{"a|b", "\"a|b\""},
		{"a<b>c", "\"a<b>c\""},
		{"quoted\"inside", "\"quoted\"\"inside\""},
		{"a\"&calc", "\"a\"\"&calc\""},
		{"%USERPROFILE%", "\"\"^%\"USERPROFILE\"^%\"\""},
		{"line1\r\nline2", "\"line1line2\""},
	}
	for _, c := range cases {
		if got := quoteCmdArg(c.in); got != c.want {
			t.Fatalf("quoteCmdArg(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSupervisorStartWaiterWakesOnStopFailed(t *testing.T) {
	spec := supervisorTestSpec(t, "waiter-stop-failed", "sleep")
	runner := &controlledTerminateRunner{
		base:    NewOSProcessRunner(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		err:     errors.New("terminate failed"),
	}
	s := NewProcessSupervisor(spec, runner, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stopErr := make(chan error, 1)
	go func() { stopErr <- s.Stop(ctx) }()
	<-runner.entered

	startErr := make(chan error, 1)
	go func() { startErr <- s.Start(ctx) }()
	time.Sleep(50 * time.Millisecond)
	close(runner.release)

	if err := <-stopErr; err == nil {
		t.Fatal("expected stop failure")
	}
	select {
	case err := <-startErr:
		if err == nil {
			t.Fatal("expected queued start waiter to fail when stop failed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued start waiter leaked and timed out")
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorStartSupersedesRestartWaiter(t *testing.T) {
	spec := supervisorTestSpec(t, "start-supersedes-restart", "sleep")
	spec.Restart.Policy = config.RestartNever
	runner := &controlledTerminateRunner{
		base:    NewOSProcessRunner(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		kill:    true,
	}
	s := NewProcessSupervisor(spec, runner, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	restartErr := make(chan error, 1)
	go func() { restartErr <- s.Restart(ctx) }()
	<-runner.entered

	startErr := make(chan error, 1)
	go func() { startErr <- s.Start(ctx) }()
	time.Sleep(50 * time.Millisecond)
	close(runner.release)

	select {
	case err := <-restartErr:
		if !errors.Is(err, ErrOperationSuperseded) {
			t.Fatalf("restart err = %v, want ErrOperationSuperseded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("restart waiter leaked")
	}
	select {
	case err := <-startErr:
		if err != nil {
			t.Fatalf("start err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start waiter leaked")
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSupervisorRestartSupersedesStartWaiter(t *testing.T) {
	spec := supervisorTestSpec(t, "restart-supersedes-start", "sleep")
	spec.Restart.Policy = config.RestartNever
	runner := &controlledTerminateRunner{
		base:    NewOSProcessRunner(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
		kill:    true,
	}
	s := NewProcessSupervisor(spec, runner, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	stopErr := make(chan error, 1)
	go func() { stopErr <- s.Stop(ctx) }()
	<-runner.entered

	startErr := make(chan error, 1)
	go func() { startErr <- s.Start(ctx) }()
	time.Sleep(50 * time.Millisecond)

	restartErr := make(chan error, 1)
	go func() { restartErr <- s.Restart(ctx) }()
	time.Sleep(50 * time.Millisecond)
	close(runner.release)

	if err := <-stopErr; err != nil {
		t.Fatalf("stop err = %v", err)
	}
	select {
	case err := <-startErr:
		if !errors.Is(err, ErrOperationSuperseded) {
			t.Fatalf("start err = %v, want ErrOperationSuperseded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("start waiter leaked")
	}
	select {
	case err := <-restartErr:
		if err != nil {
			t.Fatalf("restart err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("restart waiter leaked")
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func waitSnapshot(t *testing.T, s *ProcessSupervisor, timeout time.Duration, predicate func(ProcessSnapshot) bool) ProcessSnapshot {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		snapshot := s.Snapshot()
		if predicate(snapshot) {
			return snapshot
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("snapshot condition not reached: %+v", s.Snapshot())
	return ProcessSnapshot{}
}

// 重复关闭（或对已关闭的控制器再次执行关闭）必须立即返回：事件循环退出后信箱仍可写入，
// 若把请求投进无人处理的信箱，就会白等到强杀与回收两段超时结束（各 10 秒）。
func TestSupervisorCloseTwiceReturnsImmediately(t *testing.T) {
	s := NewProcessSupervisor(supervisorTestSpec(t, "close-twice", "sleep"), nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// 随机选择分支的问题要多试几次才稳定暴露。
	for attempt := 0; attempt < 8; attempt++ {
		started := time.Now()
		if err := s.Close(ctx); err != nil {
			t.Fatalf("second close failed: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("closing an already closed supervisor took %s", elapsed)
		}
	}
}
