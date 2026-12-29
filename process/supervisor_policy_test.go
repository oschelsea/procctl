package process

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
)

const waitLimit = 5 * time.Second

func inPhase(phase Phase) func(ProcessSnapshot) bool {
	return func(s ProcessSnapshot) bool { return s.Phase == phase }
}

func runningGeneration(generation uint64) func(ProcessSnapshot) bool {
	return func(s ProcessSnapshot) bool { return s.Phase == PhaseRunning && s.Generation == generation }
}

// README「自动重启」：never 不重启；on-failure 仅非零退出时重启；always 对退出码 0 也重启。
func TestRestartPolicyMatrix(t *testing.T) {
	cases := []struct {
		policy    config.RestartPolicy
		exitCode  int
		restarts  bool
		phase     Phase
		desired   DesiredState
		lastError string
	}{
		{config.RestartNever, 0, false, PhaseStopped, DesiredDown, ""},
		{config.RestartNever, 7, false, PhaseFailed, DesiredUp, "退出码 7"},
		{config.RestartOnFailure, 0, false, PhaseStopped, DesiredDown, ""},
		{config.RestartOnFailure, 7, true, PhaseRunning, DesiredUp, ""},
		{config.RestartAlways, 0, true, PhaseRunning, DesiredUp, ""},
		{config.RestartAlways, 7, true, PhaseRunning, DesiredUp, ""},
	}
	for _, tc := range cases {
		t.Run(string(tc.policy)+"/"+map[bool]string{true: "exit 0", false: "exit 7"}[tc.exitCode == 0], func(t *testing.T) {
			runner := newFakeRunner()
			spec := fakeSpec("svc")
			spec.Restart.Policy = tc.policy
			s := fakeSupervisor(t, spec, runner, nil)
			if err := s.Start(testCtx(t, waitLimit)); err != nil {
				t.Fatal(err)
			}
			runner.exit("svc", tc.exitCode)
			got := waitSnapshot(t, s, waitLimit, func(snapshot ProcessSnapshot) bool {
				return snapshot.LastExit != nil && snapshot.Phase == tc.phase
			})
			wantGeneration, wantRestarts := uint64(1), 0
			if tc.restarts {
				wantGeneration, wantRestarts = 2, 1
			}
			if got.Generation != wantGeneration || got.RestartCount != wantRestarts || got.DesiredState != tc.desired {
				t.Errorf("snapshot = %+v, want generation %d, restarts %d, desired %s", got, wantGeneration, wantRestarts, tc.desired)
			}
			if got.LastExit.Code != tc.exitCode || got.LastExit.Expected {
				t.Errorf("lastExit = %+v, want unexpected exit with code %d", got.LastExit, tc.exitCode)
			}
			if !strings.Contains(got.LastError, tc.lastError) || (tc.lastError == "") != (got.LastError == "") {
				t.Errorf("lastError = %q, want %q", got.LastError, tc.lastError)
			}
			if !tc.restarts && !got.StartedAt.IsZero() {
				t.Errorf("startedAt survived the exit: %s", got.StartedAt)
			}
		})
	}
}

// maxAttempts 是重试次数：初次启动之外最多再启动这么多次，随后进入 FAILED；手动 start 重新获得完整预算。
func TestRestartBudget(t *testing.T) {
	for _, attempts := range []int{0, 1, 3} {
		runner := newFakeRunner()
		runner.onStart = func(string, uint64) (int, bool) { return 1, true }
		spec := fakeSpec("svc")
		spec.Restart.MaxAttempts = attempts
		s := fakeSupervisor(t, spec, runner, nil)
		for round := 1; round <= 2; round++ {
			if err := s.Start(testCtx(t, waitLimit)); err != nil {
				t.Fatal(err)
			}
			want := uint64(round * (attempts + 1))
			got := waitSnapshot(t, s, waitLimit, func(snapshot ProcessSnapshot) bool {
				return snapshot.Phase == PhaseFailed && snapshot.Generation == want
			})
			if got.RestartCount != attempts || got.DesiredState != DesiredUp || !got.NextRestartAt.IsZero() {
				t.Errorf("maxAttempts=%d round %d: %+v", attempts, round, got)
			}
		}
	}
}

// 第 n 次重试的延迟为 min(maxDelay, initialDelay × multiplier^(n-1))。
func TestBackoffGrowsExponentiallyUpToMaxDelay(t *testing.T) {
	spec := fakeSpec("svc")
	spec.Restart.InitialDelay, spec.Restart.MaxDelay, spec.Restart.Multiplier = time.Hour, 10*time.Hour, 3
	s := fakeSupervisor(t, spec, newFakeRunner(), nil)
	s.desired = DesiredUp
	for attempt, want := range []time.Duration{time.Hour, 3 * time.Hour, 9 * time.Hour, 10 * time.Hour, 10 * time.Hour} {
		before := time.Now()
		s.scheduleBackoff()
		got := s.Snapshot()
		if delay := got.NextRestartAt.Sub(before); delay < want || delay > want+time.Minute {
			t.Errorf("attempt %d: delay = %s, want %s", attempt+1, delay, want)
		}
		if got.Phase != PhaseBackoff || got.RestartCount != attempt+1 {
			t.Errorf("attempt %d: %+v", attempt+1, got)
		}
	}
}

// 抖动落在 ±jitter 范围内，并且确实在变化（否则起不到错开重启的作用）。
func TestBackoffJitterStaysInRange(t *testing.T) {
	spec := fakeSpec("svc")
	spec.Restart.InitialDelay, spec.Restart.MaxDelay, spec.Restart.Jitter = time.Hour, time.Hour, 0.2
	s := fakeSupervisor(t, spec, newFakeRunner(), nil)
	s.desired = DesiredUp
	distinct := map[time.Duration]bool{}
	for i := 0; i < 200; i++ {
		before := time.Now()
		s.scheduleBackoff()
		delay := s.Snapshot().NextRestartAt.Sub(before)
		if delay < 48*time.Minute || delay > 72*time.Minute+time.Second {
			t.Fatalf("delay %s is outside 1h ± 20%%", delay)
		}
		distinct[delay.Round(time.Minute)] = true
	}
	if len(distinct) < 10 {
		t.Fatalf("jitter produced only %d distinct delays", len(distinct))
	}
}

// 稳定运行达到 resetAfter 后重试计数归零；resetAfter 为 0 时不归零。
func TestStableRunResetsRestartCount(t *testing.T) {
	for _, resetAfter := range []time.Duration{40 * time.Millisecond, 0} {
		runner := newFakeRunner()
		runner.onStart = func(_ string, generation uint64) (int, bool) { return 1, generation == 1 }
		spec := fakeSpec("svc")
		spec.Restart.ResetAfter = resetAfter
		s := fakeSupervisor(t, spec, runner, nil)
		if err := s.Start(testCtx(t, waitLimit)); err != nil {
			t.Fatal(err)
		}
		if got := waitSnapshot(t, s, waitLimit, runningGeneration(2)); resetAfter == 0 && got.RestartCount != 1 {
			t.Fatalf("restartCount = %d, want 1", got.RestartCount)
		}
		if resetAfter > 0 {
			waitSnapshot(t, s, waitLimit, func(snapshot ProcessSnapshot) bool { return snapshot.RestartCount == 0 })
			continue
		}
		time.Sleep(100 * time.Millisecond)
		if got := s.Snapshot(); got.RestartCount != 1 {
			t.Errorf("resetAfter=0: restartCount = %d, want it to stay 1", got.RestartCount)
		}
	}
}

// 创建进程本身失败：never 直接 FAILED；允许重启时进入 BACKOFF 并继续尝试。
func TestStartFailureFollowsRestartPolicy(t *testing.T) {
	runner := newFakeRunner()
	runner.startErr = func(_ string, generation uint64) error {
		if generation <= 2 {
			return errFakeStart
		}
		return nil
	}
	never := fakeSpec("svc")
	never.Restart.Policy = config.RestartNever
	s := fakeSupervisor(t, never, runner, nil)
	if err := s.Start(testCtx(t, waitLimit)); !errors.Is(err, errFakeStart) {
		t.Fatalf("Start = %v, want the runner's error", err)
	}
	if got := s.Snapshot(); got.Phase != PhaseFailed || got.LastError != errFakeStart.Error() || got.PID > 0 {
		t.Fatalf("never: %+v", got)
	}

	retry := fakeSupervisor(t, fakeSpec("svc"), runner, nil)
	if err := retry.Start(testCtx(t, waitLimit)); !errors.Is(err, errFakeStart) {
		t.Fatalf("Start = %v, want the runner's error", err)
	}
	got := waitSnapshot(t, retry, waitLimit, inPhase(PhaseRunning))
	if got.Generation != 3 || got.RestartCount != 2 || got.LastError != "" {
		t.Fatalf("on-failure should recover on the third attempt: %+v", got)
	}
}

// 重复的命令是幂等的：start 不产生第二个实例，stop 停止的进程可以再停一次，restart 总是换新实例。
func TestCommandsAreIdempotent(t *testing.T) {
	runner := newFakeRunner()
	s := fakeSupervisor(t, fakeSpec("svc"), runner, nil)
	ctx := testCtx(t, waitLimit)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.Stop(ctx))
	must(s.Start(ctx))
	must(s.Start(ctx))
	if got := s.Snapshot(); got.Generation != 1 || got.Phase != PhaseRunning || got.DesiredState != DesiredUp {
		t.Fatalf("after two starts: %+v", got)
	}
	must(s.Restart(ctx))
	if got := s.Snapshot(); got.Generation != 2 || got.RestartCount != 0 || got.LastExit == nil || !got.LastExit.Expected {
		t.Fatalf("after restart: %+v", got)
	}
	must(s.Stop(ctx))
	must(s.Stop(ctx))
	if got := s.Snapshot(); got.Phase != PhaseStopped || got.DesiredState != DesiredDown || got.LastError != "" || got.PID != -1 {
		t.Fatalf("after two stops: %+v", got)
	}
	must(s.Restart(ctx))
	if log := runner.log(); log != "start svc, stop svc, start svc, stop svc, start svc" {
		t.Fatalf("runner calls: %s", log)
	}
}

func TestDisabledProcessRefusesToStart(t *testing.T) {
	runner := newFakeRunner()
	spec := fakeSpec("svc")
	spec.Enabled = false
	s := fakeSupervisor(t, spec, runner, nil)
	ctx := testCtx(t, waitLimit)
	for name, err := range map[string]error{
		"start": s.Start(ctx), "restart": s.Restart(ctx), "wait": s.waitForDependencies(ctx),
	} {
		if err == nil || !strings.Contains(err.Error(), "已禁用") {
			t.Errorf("%s = %v, want a disabled error", name, err)
		}
	}
	if err := s.Stop(ctx); err != nil {
		t.Errorf("stop of a disabled process = %v", err)
	}
	if got := s.Snapshot(); got.Phase != PhaseStopped || got.DesiredState != DesiredDown || runner.log() != "" {
		t.Errorf("disabled process changed state: %+v, runner calls %q", got, runner.log())
	}
}

func TestWaitingForDependencyTransitions(t *testing.T) {
	ctx := testCtx(t, waitLimit)
	newWaiting := func() *ProcessSupervisor {
		s := fakeSupervisor(t, fakeSpec("svc"), newFakeRunner(), nil)
		if err := s.waitForDependencies(ctx); err != nil {
			t.Fatal(err)
		}
		if got := s.Snapshot(); got.Phase != PhaseWaitingDependency || got.DesiredState != DesiredUp || got.Ready() {
			t.Fatalf("waiting: %+v", got)
		}
		return s
	}

	failed := newWaiting()
	_ = failed.dependencyFailed(ctx, errors.New("依赖 db 未就绪"))
	if got := failed.Snapshot(); got.Phase != PhaseFailed || got.LastError != "依赖 db 未就绪" {
		t.Errorf("dependency failure: %+v", got)
	}
	if err := failed.Start(ctx); err != nil || failed.Snapshot().Phase != PhaseRunning {
		t.Errorf("a failed process must be startable again: %v %+v", err, failed.Snapshot())
	}
	// 已经在运行的实例不受迟到的依赖失败通知影响。
	_ = failed.dependencyFailed(ctx, errors.New("late"))
	if got := failed.Snapshot(); got.Phase != PhaseRunning || got.LastError != "" {
		t.Errorf("late dependency failure hit a running instance: %+v", got)
	}

	stopped := newWaiting()
	if err := stopped.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if got := stopped.Snapshot(); got.Phase != PhaseStopped || got.DesiredState != DesiredDown {
		t.Errorf("stop while waiting: %+v", got)
	}
}

// 健康检查连续失败达到阈值后重启实例；重试预算为 0 时进入 FAILED 并保留失败原因。
func TestUnhealthyProcessIsRestarted(t *testing.T) {
	for _, attempts := range []int{-1, 0} {
		runner := newFakeRunner()
		spec := fakeSpec("svc")
		spec.Health = fakeHealth("svc")
		spec.Restart.MaxAttempts = attempts
		var broken atomic.Bool
		s := fakeSupervisor(t, spec, runner, probeFunc(func(config.HealthSpec) error {
			if broken.Load() {
				return errors.New("connection refused")
			}
			return nil
		}))
		if err := s.Start(testCtx(t, waitLimit)); err != nil {
			t.Fatal(err)
		}
		if got := waitSnapshot(t, s, waitLimit, inPhase(PhaseRunning)); !got.Ready() || got.Health != HealthHealthy {
			t.Fatalf("healthy instance: %+v", got)
		}
		broken.Store(true)
		if attempts == 0 {
			got := waitSnapshot(t, s, waitLimit, inPhase(PhaseFailed))
			if got.Generation != 1 || got.LastError != "connection refused" || got.LastExit == nil || !got.LastExit.Expected {
				t.Errorf("exhausted budget: %+v", got)
			}
			continue
		}
		waitSnapshot(t, s, waitLimit, func(snapshot ProcessSnapshot) bool { return snapshot.Generation >= 2 })
		broken.Store(false)
		if got := waitSnapshot(t, s, waitLimit, ProcessSnapshot.Ready); got.RestartCount < 1 || got.LastError != "" {
			t.Errorf("recovered instance: %+v", got)
		}
	}
}

// never 策略的实例变为 UNHEALTHY 后保持运行，探测恢复即回到 HEALTHY。
func TestNeverPolicyRecoversFromUnhealthy(t *testing.T) {
	runner := newFakeRunner()
	spec := fakeSpec("svc")
	spec.Health = fakeHealth("svc")
	spec.Restart.Policy = config.RestartNever
	var healthy atomic.Bool
	s := fakeSupervisor(t, spec, runner, probeFunc(func(config.HealthSpec) error {
		if healthy.Load() {
			return nil
		}
		return errors.New("not yet")
	}))
	if err := s.Start(testCtx(t, waitLimit)); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, waitLimit, func(snapshot ProcessSnapshot) bool { return snapshot.Health == HealthUnhealthy && !snapshot.Ready() })
	healthy.Store(true)
	if got := waitSnapshot(t, s, waitLimit, ProcessSnapshot.Ready); got.Generation != 1 || got.LastError != "" {
		t.Fatalf("recovered: %+v", got)
	}
	if log := runner.log(); log != "start svc" {
		t.Fatalf("runner calls: %s", log)
	}
}

// 停止失败时保留实例（PID、STOP_FAILED），拒绝启动第二个实例；问题排除后可以再次停止。
func TestStopFailureKeepsInstanceUntilRetrySucceeds(t *testing.T) {
	runner := newFakeRunner()
	var refuse atomic.Bool
	refuse.Store(true)
	runner.terminate = func(string) error {
		if refuse.Load() {
			return errors.New("拒绝访问")
		}
		return nil
	}
	s := fakeSupervisor(t, fakeSpec("svc"), runner, nil)
	ctx := testCtx(t, waitLimit)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx); err == nil || !strings.Contains(err.Error(), "拒绝访问") {
		t.Fatalf("Stop = %v, want the terminate error", err)
	}
	if got := s.Snapshot(); got.Phase != PhaseStopFailed || got.PID != nonexistentPID || got.LastError != "拒绝访问" {
		t.Fatalf("after a failed stop: %+v", got)
	}
	if err := s.Start(ctx); err == nil || !strings.Contains(err.Error(), "上次停止失败") {
		t.Fatalf("Start = %v, want a refusal", err)
	}
	refuse.Store(false)
	if err := s.Stop(ctx); err != nil {
		t.Fatalf("retried Stop = %v", err)
	}
	if got := waitSnapshot(t, s, waitLimit, inPhase(PhaseStopped)); got.PID != -1 || got.LastError != "" {
		t.Fatalf("after the retry: %+v", got)
	}
}

// 注册表跟随实例：启动时登记 PID 与 generation，重启后更新，停止后移除。
func TestRegistryFollowsInstance(t *testing.T) {
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	s := NewProcessSupervisor(fakeSpec("svc"), newFakeRunner(), nil, registry)
	ctx := testCtx(t, waitLimit)
	defer s.Close(ctx)
	for generation, command := range []func() error{func() error { return s.Start(ctx) }, func() error { return s.Restart(ctx) }} {
		if err := command(); err != nil {
			t.Fatal(err)
		}
		record, ok := registry.Get("svc")
		if !ok || record.Pid != nonexistentPID || record.Generation != uint64(generation+1) || record.CommandFingerprint == "" {
			t.Fatalf("record = %+v, %v; want generation %d", record, ok, generation+1)
		}
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if record, ok := registry.Get("svc"); ok {
		t.Fatalf("record survived stop: %+v", record)
	}
}

func TestClosedSupervisorRejectsCommands(t *testing.T) {
	runner := newFakeRunner()
	s := fakeSupervisor(t, fakeSpec("svc"), runner, nil)
	ctx := testCtx(t, waitLimit)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot(); got.Phase != PhaseStopped || got.PID != -1 {
		t.Fatalf("Close left the instance behind: %+v", got)
	}
	for name, err := range map[string]error{"start": s.Start(ctx), "stop": s.Stop(ctx), "restart": s.Restart(ctx)} {
		if err == nil || !strings.Contains(err.Error(), "已关闭") {
			t.Errorf("%s after Close = %v", name, err)
		}
	}
	if log := runner.log(); log != "start svc, stop svc" {
		t.Errorf("runner calls: %s", log)
	}
}

func TestSnapshotIsIndependentCopy(t *testing.T) {
	info := &ExitInfo{Code: 3}
	copied := cloneExitInfo(info)
	copied.Code = 9
	if info.Code != 3 || cloneExitInfo(nil) != nil {
		t.Fatal("cloneExitInfo shares state")
	}
}
