package process

import (
	"context"
	"errors"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
)

func resultErrors(results []ProcessOperationResult) map[string]error {
	byName := map[string]error{}
	for _, result := range results {
		byName[result.Name] = result.Err
	}
	return byName
}

func TestNewControllerValidatesSpecs(t *testing.T) {
	a, b := fakeSpec("a", "b"), fakeSpec("b", "a")
	for name, specs := range map[string][]config.ProcessSpec{
		"no processes": nil, "cycle": {a, b}, "duplicate": {fakeSpec("a"), fakeSpec("a")}, "missing dependency": {fakeSpec("a", "ghost")},
	} {
		if _, err := NewController(specs, nil); err == nil {
			t.Errorf("%s: invalid configuration was accepted", name)
		}
	}
	if _, err := topologicalOrder([]config.ProcessSpec{a, b}); err == nil {
		t.Error("topologicalOrder must detect cycles on its own")
	}
}

func TestUnknownProcessNames(t *testing.T) {
	c := fakeController(t, newFakeRunner(), nil, fakeSpec("api"))
	ctx := testCtx(t, waitLimit)
	for operation, err := range map[string]error{
		"start": c.StartProcess(ctx, "ghost"), "stop": c.StopProcess(ctx, "ghost"), "restart": c.RestartProcess(ctx, "ghost"),
	} {
		if err == nil || !strings.Contains(err.Error(), "进程不存在: ghost") {
			t.Errorf("%s = %v", operation, err)
		}
	}
	if _, ok := c.Snapshot("ghost"); ok {
		t.Error("snapshot of an unknown process")
	}
}

// 启动单个进程时按顺序拉起它的全部依赖，不碰无关进程；关闭顺序与启动相反。
func TestStartProcessPullsInDependenciesInOrder(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("web", "api"), fakeSpec("api", "db"), fakeSpec("db"), fakeSpec("other"))
	ctx := testCtx(t, waitLimit)
	if err := c.StartProcess(ctx, "web"); err != nil {
		t.Fatal(err)
	}
	if log := runner.log(); log != "start db, start api, start web" {
		t.Fatalf("start order: %s", log)
	}
	runner.resetLog()
	requireAllOK(t, c.StopAll(ctx))
	if log := runner.log(); log != "stop web, stop api, stop db" {
		t.Fatalf("stop order: %s", log)
	}
	// stop-all 之后控制器仍接受启动。
	if err := c.StartProcess(ctx, "db"); err != nil {
		t.Fatalf("start after stop-all: %v", err)
	}
	var names []string
	for _, snapshot := range c.Snapshots() {
		names = append(names, snapshot.Name)
	}
	if got := strings.Join(names, ","); got != "api,db,other,web" {
		t.Fatalf("snapshots are not sorted by name: %s", got)
	}
}

// autoStart: false 的进程只有被自动启动的进程依赖时才会随 StartAll 启动。
func TestStartAllHonorsAutoStart(t *testing.T) {
	runner := newFakeRunner()
	manual, needed, off := fakeSpec("manual"), fakeSpec("needed"), fakeSpec("off")
	manual.AutoStart, needed.AutoStart, off.Enabled = false, false, false
	c := fakeController(t, runner, nil, manual, needed, off, fakeSpec("web", "needed"))
	results := c.StartAll(testCtx(t, waitLimit))
	requireAllOK(t, results)
	if log := runner.log(); log != "start needed, start web" || len(results) != 2 {
		t.Fatalf("started: %s; results: %+v", log, results)
	}
	if got := mustSnapshot(t, c, "manual"); got.DesiredState != DesiredDown {
		t.Fatalf("manual process: %+v", got)
	}
}

// 依赖被禁用时下游不能启动，状态要写明原因；与它无关的进程照常启动。
func TestDisabledDependencyBlocksDependents(t *testing.T) {
	runner := newFakeRunner()
	db := fakeSpec("db")
	db.Enabled = false
	c := fakeController(t, runner, nil, db, fakeSpec("api", "db"), fakeSpec("web", "api"), fakeSpec("cache"))
	ctx := testCtx(t, waitLimit)
	errs := resultErrors(c.StartAll(ctx))
	if errs["cache"] != nil || errs["api"] == nil || errs["web"] == nil {
		t.Fatalf("results: %v", errs)
	}
	for _, name := range []string{"api", "web"} {
		if got := mustSnapshot(t, c, name); got.Phase != PhaseFailed || !strings.Contains(got.LastError, "已禁用") {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for operation, err := range map[string]error{"start": c.StartProcess(ctx, "api"), "restart": c.RestartProcess(ctx, "api"), "restart self": c.RestartProcess(ctx, "db")} {
		if err == nil || !strings.Contains(err.Error(), "已禁用") {
			t.Errorf("%s = %v", operation, err)
		}
	}
	if log := runner.log(); log != "start cache" {
		t.Errorf("started: %s", log)
	}
}

// 下游必须等依赖通过健康检查，而不只是等它的进程被创建。
func TestDependentWaitsForHealthyDependency(t *testing.T) {
	runner := newFakeRunner()
	db := fakeSpec("db")
	db.Health = fakeHealth("db")
	db.Health.FailureThreshold = 1 << 30
	var healthy atomic.Bool
	c := fakeController(t, runner, probeFunc(func(config.HealthSpec) error {
		if healthy.Load() {
			return nil
		}
		return errors.New("warming up")
	}), db, fakeSpec("web", "db"))
	done := make(chan []ProcessOperationResult, 1)
	ctx := testCtx(t, waitLimit)
	go func() { done <- c.StartAll(ctx) }()
	for deadline := time.Now().Add(waitLimit); !runner.started("db") && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if got := mustSnapshot(t, c, "web"); runner.started("web") || got.Phase != PhaseWaitingDependency {
		t.Fatalf("dependent did not wait: %s, %+v", runner.log(), got)
	}
	healthy.Store(true)
	requireAllOK(t, <-done)
	if log := runner.log(); log != "start db, start web" {
		t.Fatalf("start order: %s", log)
	}
}

// 同一层级并行启动：a 要等 b 启动后才健康，串行启动会永远卡住。
func TestSameLevelStartsInParallel(t *testing.T) {
	runner := newFakeRunner()
	a, b := fakeSpec("a"), fakeSpec("b")
	a.Priority, b.Priority = 1, 2
	a.Health = fakeHealth("a")
	a.Health.FailureThreshold = 1 << 30
	c := fakeController(t, runner, probeFunc(func(config.HealthSpec) error {
		if runner.started("b") {
			return nil
		}
		return errors.New("waiting for b")
	}), a, b)
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
}

// 重启一个进程不连带重启依赖它的进程，但会先拉起它自己停着的依赖。
func TestRestartProcessScope(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("api", "db"), fakeSpec("web", "api"))
	ctx := testCtx(t, waitLimit)
	requireAllOK(t, c.StartAll(ctx))
	runner.resetLog()
	if err := c.RestartProcess(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if log := runner.log(); log != "stop api, start api" {
		t.Fatalf("restart touched other processes: %s", log)
	}
	if err := c.StopProcess(ctx, "db"); err != nil {
		t.Fatal(err)
	}
	runner.resetLog()
	if err := c.RestartProcess(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if log := runner.log(); log != "start db, stop api, start api" {
		t.Fatalf("restart with a stopped dependency: %s", log)
	}
}

// 关闭开始后拒绝一切会拉起进程的操作；停止也交给关闭流程按依赖顺序进行，不再占用操作门。
func TestShutdownGate(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("api"), fakeSpec("worker"))
	ctx := testCtx(t, waitLimit)
	requireAllOK(t, c.StartAll(ctx))
	if c.IsShuttingDown() {
		t.Fatal("shutdown reported before it began")
	}
	c.BeginShutdown()
	_, reloadErr := c.Reload(ctx, []config.ProcessSpec{fakeSpec("api")})
	for operation, err := range map[string]error{
		"start": c.StartProcess(ctx, "api"), "restart": c.RestartProcess(ctx, "api"),
		"start-all": c.StartAll(ctx)[0].Err, "reload": reloadErr,
	} {
		if err == nil || !strings.Contains(err.Error(), "正在关闭") {
			t.Errorf("%s during shutdown = %v", operation, err)
		}
	}
	if err := c.StopProcess(ctx, "api"); !errors.Is(err, errStopHandedOver) {
		t.Errorf("stop during shutdown = %v", err)
	}
	if log := runner.log(); strings.Contains(log, "stop") {
		t.Errorf("events = %q", log)
	}
	if !c.IsShuttingDown() {
		t.Error("shutdown gate was reopened")
	}
}

// 停止的预算用完后，还没来得及停的进程必须如实报告。没有实例在运行的也可能需要停止：
// 退避中的到时间会自行重启，主进程已退出的可能还留着它启动的服务。
func TestStopAllReportsProcessesItNeverReached(t *testing.T) {
	runner := newFakeRunner()
	crash, done, idle := fakeSpec("backoff"), fakeSpec("done"), fakeSpec("idle")
	crash.Restart.InitialDelay, crash.Restart.MaxDelay = time.Hour, time.Hour
	failed := fakeSpec("failed")
	failed.Restart.Policy = config.RestartNever
	runner.onStart = func(name string, _ uint64) (int, bool) {
		return map[string]int{"backoff": 1, "failed": 1}[name], name != "running"
	}
	c := fakeController(t, runner, nil, fakeSpec("running"), crash, done, failed, idle)
	ctx := testCtx(t, waitLimit)
	for name, phase := range map[string]Phase{"running": PhaseRunning, "backoff": PhaseBackoff, "done": PhaseStopped, "failed": PhaseFailed} {
		requireNoError(t, c.supervisors[name].Start(ctx))
		waitSnapshot(t, c.supervisors[name], waitLimit, inPhase(phase))
	}
	expired, cancel := context.WithCancel(ctx)
	cancel()
	unreached := func() string {
		var names []string
		for _, result := range c.stopAllLocked(expired) {
			if result.Err == nil || !strings.Contains(result.Err.Error(), "尚未停止") {
				t.Errorf("%s: err = %v", result.Name, result.Err)
			}
			names = append(names, result.Name)
		}
		sort.Strings(names)
		return strings.Join(names, " ")
	}
	if got := unreached(); got != "backoff running" {
		t.Errorf("reported = %q", got)
	}

	// done 的主进程已正常退出，但它启动的服务还在运行。
	c.registry = NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	service := startTreeSurvivor(t)
	c.registry.RecordLeftovers("done", []treeMember{service})
	if got := unreached(); got != "backoff done running" {
		t.Errorf("with a leftover service: reported = %q", got)
	}
	forceKillProcess(service.pid)
	waitPidGone(service.pid, 10*time.Second)
	if got := unreached(); got != "backoff running" {
		t.Errorf("after the service exited: reported = %q", got)
	}
}

// StopAll 只回报停止失败的进程，并且不因其中一个失败而放弃其余的。
func TestStopAllReportsOnlyFailures(t *testing.T) {
	runner := newFakeRunner()
	runner.terminate = func(name string) error {
		if name == "stuck" {
			return errors.New("拒绝访问")
		}
		return nil
	}
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("stuck", "db"), fakeSpec("ok", "db"))
	ctx := testCtx(t, waitLimit)
	requireAllOK(t, c.StartAll(ctx))
	results := c.StopAll(ctx)
	if len(results) != 1 || results[0].Name != "stuck" || results[0].Err == nil {
		t.Fatalf("results = %+v", results)
	}
	for _, name := range []string{"db", "ok"} {
		waitSnapshot(t, c.supervisors[name], waitLimit, inPhase(PhaseStopped))
	}
	runner.mu.Lock()
	runner.terminate = nil
	runner.mu.Unlock()
}
