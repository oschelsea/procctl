package process

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
)

// 内容为 null 的注册表与其他损坏内容一样，应按空表处理。
func TestRegistryToleratesNullFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	if err := os.WriteFile(path, []byte("null"), 0644); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic: %v", r)
		}
	}()
	NewPidRegistry(path).Record("api", os.Getpid())
	if record, ok := NewPidRegistry(path).Get("api"); !ok || record.Pid != os.Getpid() {
		t.Fatalf("record after rebuilding = %+v, %v", record, ok)
	}
}

// 命令的等待时间由调用方的 ctx 决定；另一项编排正在进行时也不能超出预算。
func TestStopHonorsContextWhileStartupIsRunning(t *testing.T) {
	db := fakeSpec("db")
	db.Health = fakeHealth("db")
	db.Health.FailureThreshold = 1 << 30
	runner := newFakeRunner()
	c := fakeController(t, runner, probeFunc(func(config.HealthSpec) error { return errors.New("never ready") }), db)
	startCtx := testCtx(t, 2*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); c.StartAll(startCtx) }()
	for deadline := time.Now().Add(waitLimit); !runner.started("db") && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	begin := time.Now()
	err := c.StopProcess(testCtx(t, 200*time.Millisecond), "db")
	elapsed := time.Since(begin)
	<-done
	if elapsed > time.Second {
		t.Fatalf("stop with a 200ms budget returned after %s (err = %v)", elapsed.Round(time.Millisecond), err)
	}
}

// 编排因超时中止后，没有启动的进程必须落到终态，不能一直显示"等待依赖"而无人再处理它。
// 场景：web 只依赖已就绪的 db，但同一层的 slow 迟迟不就绪，把整个编排的预算耗尽。
func TestTimedOutStartupLeavesNoProcessWaiting(t *testing.T) {
	slow := fakeSpec("slow")
	slow.Health = fakeHealth("slow")
	slow.Health.FailureThreshold = 1 << 30
	for round := 1; round <= 5; round++ {
		runner := newFakeRunner()
		c := fakeController(t, runner, probeFunc(func(config.HealthSpec) error { return errors.New("never ready") }),
			fakeSpec("db"), slow, fakeSpec("web", "db"))
		results := resultErrors(c.StartAll(testCtx(t, 60*time.Millisecond)))
		time.Sleep(20 * time.Millisecond)
		got := mustSnapshot(t, c, "web")
		if got.Phase != PhaseFailed || got.LastError == "" || !errors.Is(results["web"], context.DeadlineExceeded) {
			t.Fatalf("round %d: orchestration has ended (web: %v), web is %s/%s (%q)", round, results["web"], got.Phase, got.DesiredState, got.LastError)
		}
		if runner.started("web") {
			t.Fatalf("round %d: web was launched after the budget had run out", round)
		}
		// 不是终局：预算充足时仍可单独启动。
		if err := c.StartProcess(testCtx(t, waitLimit), "web"); err != nil {
			t.Fatal(err)
		}
	}
}

// 所有操作共用一个操作门，每一个都只能等到自己的预算用完为止；没有轮到的操作不产生任何影响。
func TestOperationsHonorContextWhileAnotherIsRunning(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"))
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	runner.resetLog()
	single := func(results []ProcessOperationResult) error {
		if len(results) != 1 {
			return errors.New("want exactly one result")
		}
		return results[0].Err
	}
	operations := map[string]func(context.Context) error{
		"start":     func(ctx context.Context) error { return c.StartProcess(ctx, "db") },
		"stop":      func(ctx context.Context) error { return c.StopProcess(ctx, "db") },
		"restart":   func(ctx context.Context) error { return c.RestartProcess(ctx, "db") },
		"start-all": func(ctx context.Context) error { return single(c.StartAll(ctx)) },
		"stop-all":  func(ctx context.Context) error { return single(c.StopAll(ctx)) },
		"reload": func(ctx context.Context) error {
			_, err := c.Reload(ctx, []config.ProcessSpec{fakeSpec("other")})
			return err
		},
	}
	if err := c.acquireOp(context.Background()); err != nil {
		t.Fatal(err)
	}
	for name, operation := range operations {
		begin := time.Now()
		err := operation(testCtx(t, 30*time.Millisecond))
		if elapsed := time.Since(begin); !errors.Is(err, context.DeadlineExceeded) || elapsed > 2*time.Second {
			t.Errorf("%s: %v after %s", name, err, elapsed)
		}
	}
	c.releaseOp()
	if got := mustSnapshot(t, c, "db"); got.Phase != PhaseRunning || runner.log() != "" {
		t.Errorf("abandoned operations had an effect: %s, events %q", got.Phase, runner.log())
	}
	// 门已正常释放，后续操作不受影响。
	if err := c.StopProcess(testCtx(t, waitLimit), "db"); err != nil {
		t.Error(err)
	}
}

// 关闭控制器例外：即使预算用完也要等到进行中的操作结束再停止进程，不能丢下它们直接返回。
func TestShutdownWaitsForRunningOperation(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"))
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	if err := c.acquireOp(context.Background()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ctx := testCtx(t, waitLimit)
	go func() { defer close(done); c.Shutdown(ctx) }()
	select {
	case <-done:
		t.Error("shutdown finished while another operation was still running")
	case <-time.After(100 * time.Millisecond):
	}
	c.releaseOp()
	<-done
	if got := runner.log(); got != "start db, stop db" {
		t.Errorf("events = %q", got)
	}
}

// slowStopLog 让"进程已停止"这行日志写得很慢（磁盘或终端繁忙），把应答与状态发布之间的窗口放大到可稳定观察。
type slowStopLog struct{ slog.Handler }

func (h slowStopLog) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "进程已停止" {
		time.Sleep(200 * time.Millisecond)
	}
	return h.Handler.Handle(ctx, record)
}

// stop 成功返回之后，状态必须已经是 STOPPED：调用方（交互 Shell、RPC）紧接着就会查询状态。
func TestStopReturnsAfterStateIsPublished(t *testing.T) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slowStopLog{slog.NewTextHandler(io.Discard, nil)}))
	s := fakeSupervisor(t, fakeSpec("svc"), newFakeRunner(), nil)
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := testCtx(t, waitLimit)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot(); got.Phase != PhaseStopped || got.PID != -1 {
		t.Fatalf("stop has returned, but the state is %s with PID %d", got.Phase, got.PID)
	}
}

// README：命令"失败返回 1 并输出原因"。目标进程根本没能创建时，不能因为稍后会重试就报告成功。
func TestStartReportsLaunchFailure(t *testing.T) {
	runner := newFakeRunner()
	runner.startErr = func(string, uint64) error { return errFakeStart }
	spec := fakeSpec("api")
	spec.Restart.InitialDelay, spec.Restart.MaxDelay = time.Hour, time.Hour
	c := fakeController(t, runner, nil, spec)
	ctx := testCtx(t, waitLimit)
	if err := c.StartProcess(ctx, "api"); !errors.Is(err, errFakeStart) {
		t.Errorf("start = %v, want %v", err, errFakeStart)
	}
	if err := c.RestartProcess(ctx, "api"); !errors.Is(err, errFakeStart) {
		t.Errorf("restart = %v, want %v", err, errFakeStart)
	}
	// 报告失败不取消重试。
	if got := mustSnapshot(t, c, "api"); got.Phase != PhaseBackoff || got.DesiredState != DesiredUp {
		t.Errorf("state after the failed start: %s/%s, want a pending retry", got.Phase, got.DesiredState)
	}
}

// 登记了多个残留进程时要全部终止，之后才移除登记。
func TestCleanupTerminatesEveryRecordedLeftover(t *testing.T) {
	spec, first := startLeftover(t, "many-leftovers")
	_, second := startLeftover(t, "many-leftovers")
	registry := writeRegistryFile(t, PidRecord{Name: spec.Name, Leftovers: []ProcessIdentity{
		{Pid: first.PID, CreateTime: processCreateTime(first.PID)}, {Pid: second.PID, CreateTime: processCreateTime(second.PID)},
	}})
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
	if !waitLeftoverExit(first, 5*time.Second) || !waitLeftoverExit(second, 5*time.Second) {
		t.Fatal("a recorded leftover is still running")
	}
	if _, ok := registry.Get(spec.Name); ok {
		t.Fatal("registry record should be removed once every leftover is gone")
	}
}

// 终止前再次核对身份：PID 已被另一个进程使用时，那个进程及其子进程都不能受影响。
func TestTerminateProcessTreeSparesReusedPid(t *testing.T) {
	spec, pidFile := orphanSpec(t, "reused-pid")
	spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_child"
	handle := startIO(t, spec)
	for deadline := time.Now().Add(waitLimit); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
			break
		}
	}
	child := readChildPid(t, pidFile)
	actual := processCreateTime(handle.PID)
	if actual == 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}
	for _, recorded := range []int64{actual - 60_000, actual + 60_000} {
		terminateProcessTree(testCtx(t, waitLimit), treeMember{pid: handle.PID, createTime: recorded}, 100*time.Millisecond)
	}
	if waitLeftoverExit(handle, 300*time.Millisecond) || !newTreeMember(child).alive() {
		t.Fatal("a process that merely reuses the PID was terminated")
	}
	terminateProcessTree(testCtx(t, waitLimit), treeMember{pid: handle.PID, createTime: actual}, 100*time.Millisecond)
	if !waitLeftoverExit(handle, 5*time.Second) || !waitPidGone(child, 5*time.Second) {
		t.Fatal("the tree itself must be terminated completely")
	}
}
