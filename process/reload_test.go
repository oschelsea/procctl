package process

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

// startedController 用 specs 创建控制器并启动全部自动启动的进程，测试结束时关闭。
func startedController(t *testing.T, specs ...config.ProcessSpec) (*Controller, context.Context) {
	t.Helper()
	controller, err := NewController(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		controller.Shutdown(shutdownCtx)
		cancel()
	})
	for _, result := range controller.StartAll(ctx) {
		if result.Err != nil {
			t.Fatalf("start %s: %v", result.Name, result.Err)
		}
	}
	return controller, ctx
}

// revised 返回内容有变化的配置副本（多一个环境变量）。
func revised(spec config.ProcessSpec) config.ProcessSpec {
	clone := spec.Clone()
	clone.Exec.Environment["GO_HELPER_REVISION"] = "2"
	return clone
}

func reloadByName(t *testing.T, results []ReloadResult) map[string]ReloadResult {
	t.Helper()
	byName := make(map[string]ReloadResult, len(results))
	for _, result := range results {
		if _, duplicate := byName[result.Name]; duplicate {
			t.Fatalf("duplicate reload result for %s: %+v", result.Name, results)
		}
		byName[result.Name] = result
	}
	return byName
}

func mustSnapshot(t *testing.T, controller *Controller, name string) ProcessSnapshot {
	t.Helper()
	snapshot, ok := controller.Snapshot(name)
	if !ok {
		t.Fatalf("process %s is not managed", name)
	}
	return snapshot
}

func managedNames(controller *Controller) string {
	var names []string
	for _, snapshot := range controller.Snapshots() {
		names = append(names, snapshot.Name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// 重载只动有变化的进程：没改的保持原实例，改了的换成新配置的实例，删掉的停止并移出管理，新增的启动。
func TestReloadOnlyTouchesProcessesThatChanged(t *testing.T) {
	kept := supervisorTestSpec(t, "kept", "sleep")
	changed := supervisorTestSpec(t, "changed", "sleep")
	removed := supervisorTestSpec(t, "removed", "sleep")
	controller, ctx := startedController(t, kept, changed, removed)
	before := map[string]ProcessSnapshot{}
	for _, name := range []string{"kept", "changed", "removed"} {
		before[name] = mustSnapshot(t, controller, name)
	}

	added := supervisorTestSpec(t, "added", "sleep")
	results, err := controller.Reload(ctx, []config.ProcessSpec{kept.Clone(), revised(changed), added})
	if err != nil {
		t.Fatal(err)
	}
	byName := reloadByName(t, results)
	want := map[string]ReloadResult{
		"kept":    {Name: "kept", Action: ReloadUnchanged},
		"changed": {Name: "changed", Action: ReloadChanged, Started: true},
		"removed": {Name: "removed", Action: ReloadRemoved},
		"added":   {Name: "added", Action: ReloadAdded, Started: true},
	}
	if len(byName) != len(want) {
		t.Fatalf("reload results = %+v", results)
	}
	for name, expected := range want {
		if got := byName[name]; got != expected {
			t.Errorf("reload result for %s = %+v, want %+v", name, got, expected)
		}
	}
	if names := managedNames(controller); names != "added,changed,kept" {
		t.Fatalf("managed processes after reload = %s", names)
	}

	keptNow := mustSnapshot(t, controller, "kept")
	if keptNow.PID != before["kept"].PID || keptNow.Generation != before["kept"].Generation || !keptNow.Ready() {
		t.Fatalf("unchanged process was disturbed: before %+v, after %+v", before["kept"], keptNow)
	}
	changedNow := mustSnapshot(t, controller, "changed")
	if !changedNow.Ready() || changedNow.PID == before["changed"].PID {
		t.Fatalf("changed process was not replaced by a new instance: before %+v, after %+v", before["changed"], changedNow)
	}
	if revision := controller.supervisors["changed"].Spec().Exec.Environment["GO_HELPER_REVISION"]; revision != "2" {
		t.Fatalf("changed process is not managed with the new configuration: revision %q", revision)
	}
	if !mustSnapshot(t, controller, "added").Ready() {
		t.Fatalf("added process was not started: %+v", mustSnapshot(t, controller, "added"))
	}
	for _, name := range []string{"changed", "removed"} {
		if !waitPidGone(before[name].PID, 5*time.Second) {
			t.Errorf("old instance of %s (pid %d) is still running after reload", name, before[name].PID)
		}
	}
	if _, ok := controller.Snapshot("removed"); ok {
		t.Fatal("removed process is still managed")
	}
	if err := controller.StartProcess(ctx, "removed"); err == nil {
		t.Fatal("a removed process could still be started")
	}
}

// 新配置有问题时整体拒绝：不能出现"停了一半才发现配置不对"。
func TestReloadRejectsInvalidConfigAndChangesNothing(t *testing.T) {
	first := supervisorTestSpec(t, "first", "sleep")
	second := supervisorTestSpec(t, "second", "sleep")
	controller, ctx := startedController(t, first, second)
	before := controller.Snapshots()

	danglingDependency := revised(first)
	danglingDependency.Dependencies = []string{"ghost"}
	cycleA, cycleB := revised(first), revised(second)
	cycleA.Dependencies = []string{"second"}
	cycleB.Dependencies = []string{"first"}
	noCommand := revised(second)
	noCommand.Exec.Command = ""
	invalid := map[string][]config.ProcessSpec{
		"empty":               nil,
		"dangling dependency": {danglingDependency, second},
		"dependency cycle":    {cycleA, cycleB},
		"missing command":     {first, noCommand},
		"duplicate name":      {first, first},
	}
	for label, specs := range invalid {
		if results, err := controller.Reload(ctx, specs); err == nil {
			t.Errorf("%s: invalid configuration was accepted: %+v", label, results)
		}
	}

	after := controller.Snapshots()
	if len(after) != len(before) {
		t.Fatalf("process set changed after rejected reloads: %+v", after)
	}
	for i := range before {
		if after[i].Name != before[i].Name || after[i].PID != before[i].PID || after[i].Generation != before[i].Generation || !after[i].Ready() {
			t.Errorf("process %s was disturbed by a rejected reload: before %+v, after %+v", before[i].Name, before[i], after[i])
		}
	}
}

// 改动一个停着的进程不会把它拉起来——除非这次改动就是让它自动启动（启用它，或打开 autoStart）。
func TestReloadKeepsStoppedProcessStoppedUnlessNewlyAutoStarted(t *testing.T) {
	stopped := supervisorTestSpec(t, "stopped-by-operator", "sleep")
	manual := supervisorTestSpec(t, "manual-start", "sleep")
	manual.AutoStart = false
	disabled := supervisorTestSpec(t, "disabled", "sleep")
	disabled.Enabled = false
	stillManual := supervisorTestSpec(t, "still-manual", "sleep")
	stillManual.AutoStart = false
	controller, ctx := startedController(t, stopped, manual, disabled, stillManual)
	if err := controller.StopProcess(ctx, stopped.Name); err != nil {
		t.Fatal(err)
	}

	nowAuto := manual.Clone()
	nowAuto.AutoStart = true
	nowEnabled := disabled.Clone()
	nowEnabled.Enabled = true
	results, err := controller.Reload(ctx, []config.ProcessSpec{revised(stopped), nowAuto, nowEnabled, revised(stillManual)})
	if err != nil {
		t.Fatal(err)
	}
	byName := reloadByName(t, results)
	for name, wantStarted := range map[string]bool{
		stopped.Name:     false,
		manual.Name:      true,
		disabled.Name:    true,
		stillManual.Name: false,
	} {
		result := byName[name]
		if result.Action != ReloadChanged || result.Err != nil || result.Started != wantStarted {
			t.Errorf("reload result for %s = %+v, want changed with started=%v", name, result, wantStarted)
		}
		snapshot := mustSnapshot(t, controller, name)
		if wantStarted && !snapshot.Ready() {
			t.Errorf("%s should be running after reload: %+v", name, snapshot)
		}
		if !wantStarted && (snapshot.Phase != PhaseStopped || snapshot.PID > 0 || snapshot.DesiredState != DesiredDown) {
			t.Errorf("%s should have stayed stopped: %+v", name, snapshot)
		}
	}
	// 保持停止的进程也已换成新配置：之后手动启动用的是新配置。
	if revision := controller.supervisors[stopped.Name].Spec().Exec.Environment["GO_HELPER_REVISION"]; revision != "2" {
		t.Fatalf("stopped process did not receive the new configuration: revision %q", revision)
	}
	if err := controller.StartProcess(ctx, stopped.Name); err != nil {
		t.Fatal(err)
	}
	if !mustSnapshot(t, controller, stopped.Name).Ready() {
		t.Fatal("stopped process could not be started with the new configuration")
	}
}

// 在新配置里禁用一个进程：重载后它被停掉，且不能再被启动。
func TestReloadStopsProcessThatBecameDisabled(t *testing.T) {
	service := supervisorTestSpec(t, "service", "sleep")
	other := supervisorTestSpec(t, "other", "sleep")
	controller, ctx := startedController(t, service, other)
	oldPID := mustSnapshot(t, controller, "service").PID

	nowDisabled := service.Clone()
	nowDisabled.Enabled = false
	results, err := controller.Reload(ctx, []config.ProcessSpec{nowDisabled, other})
	if err != nil {
		t.Fatal(err)
	}
	if result := reloadByName(t, results)["service"]; result.Action != ReloadChanged || result.Started || result.Err != nil {
		t.Fatalf("reload result = %+v", result)
	}
	snapshot := mustSnapshot(t, controller, "service")
	if snapshot.Enabled || snapshot.PID > 0 || snapshot.Phase != PhaseStopped {
		t.Fatalf("disabled process is not stopped: %+v", snapshot)
	}
	if !waitPidGone(oldPID, 5*time.Second) {
		t.Fatalf("instance %d of the disabled process is still running", oldPID)
	}
	if err := controller.StartProcess(ctx, "service"); err == nil {
		t.Fatal("a disabled process could be started after reload")
	}
}

// 变更后的进程按新的依赖关系启动：新增的依赖先就绪；它依赖的进程若停着（即使配置没变）也会被拉起。
func TestReloadStartsDependenciesOfRestartedProcessFirst(t *testing.T) {
	app := supervisorTestSpec(t, "app", "sleep")
	cache := supervisorTestSpec(t, "cache", "sleep")
	controller, ctx := startedController(t, app, cache)
	if err := controller.StopProcess(ctx, "cache"); err != nil {
		t.Fatal(err)
	}
	oldAppPID := mustSnapshot(t, controller, "app").PID

	database := supervisorTestSpec(t, "database", "sleep")
	database.AutoStart = false // 不会自己启动，只能因为被依赖而启动
	appWithDependencies := app.Clone()
	appWithDependencies.Dependencies = []string{"database", "cache"}
	results, err := controller.Reload(ctx, []config.ProcessSpec{appWithDependencies, cache.Clone(), database})
	if err != nil {
		t.Fatal(err)
	}
	byName := reloadByName(t, results)
	want := map[string]ReloadResult{
		"app":      {Name: "app", Action: ReloadChanged, Started: true},
		"cache":    {Name: "cache", Action: ReloadUnchanged, Started: true},
		"database": {Name: "database", Action: ReloadAdded, Started: true},
	}
	for name, expected := range want {
		if got := byName[name]; got != expected {
			t.Errorf("reload result for %s = %+v, want %+v", name, got, expected)
		}
	}
	appNow := mustSnapshot(t, controller, "app")
	if !appNow.Ready() || appNow.PID == oldAppPID {
		t.Fatalf("app was not restarted with the new dependencies: %+v", appNow)
	}
	for _, dependency := range []string{"database", "cache"} {
		snapshot := mustSnapshot(t, controller, dependency)
		if !snapshot.Ready() {
			t.Fatalf("dependency %s is not running: %+v", dependency, snapshot)
		}
		if snapshot.StartedAt.After(appNow.StartedAt) {
			t.Errorf("dependency %s started after app (%s > %s)", dependency, snapshot.StartedAt, appNow.StartedAt)
		}
	}
}

// 配置没有任何变化时，重载不动任何进程。
func TestReloadWithIdenticalConfigIsANoOp(t *testing.T) {
	first := supervisorTestSpec(t, "first", "sleep")
	second := supervisorTestSpec(t, "second", "sleep")
	second.Dependencies = []string{"first"}
	controller, ctx := startedController(t, first, second)
	before := controller.Snapshots()

	results, err := controller.Reload(ctx, []config.ProcessSpec{second.Clone(), first.Clone()})
	if err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		if result.Action != ReloadUnchanged || result.Started || result.Err != nil {
			t.Errorf("identical configuration produced %+v", result)
		}
	}
	after := controller.Snapshots()
	for i := range before {
		if after[i].PID != before[i].PID || after[i].Generation != before[i].Generation {
			t.Errorf("process %s was restarted by a no-op reload", before[i].Name)
		}
	}
}

func TestReloadRefusedWhileShuttingDownOrOutOfBudget(t *testing.T) {
	service := supervisorTestSpec(t, "service", "sleep")
	controller, ctx := startedController(t, service)
	before := mustSnapshot(t, controller, "service")
	replacement := []config.ProcessSpec{revised(service)}

	expired, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := controller.Reload(expired, replacement); err == nil {
		t.Fatal("reload with an exhausted budget must be refused before touching any process")
	}
	controller.BeginShutdown()
	if _, err := controller.Reload(ctx, replacement); err == nil {
		t.Fatal("reload during shutdown must be refused")
	}
	after := mustSnapshot(t, controller, "service")
	if after.PID != before.PID || after.Generation != before.Generation {
		t.Fatalf("a refused reload restarted the process: before %+v, after %+v", before, after)
	}
}

// 停止旧实例就用完了预算：新配置照样生效，没来得及启动的进程要说明原因和补救办法，之后可以单独启动。
func TestReloadThatRunsOutOfBudgetAfterStopping(t *testing.T) {
	runner := newFakeRunner()
	runner.graceful = func(ctx context.Context, _ string) error { <-ctx.Done(); return nil }
	web := fakeSpec("web")
	web.Shutdown.Timeout = time.Minute
	c := fakeController(t, runner, nil, web)
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	changed := web.Clone()
	changed.DisplayName = "新名称"
	results, err := c.Reload(testCtx(t, 300*time.Millisecond), []config.ProcessSpec{changed})
	requireNoError(t, err)
	if len(results) != 1 || results[0].Started || results[0].Err == nil || !strings.Contains(results[0].Err.Error(), "重载预算已用尽") {
		t.Fatalf("results = %+v", results)
	}
	if got := mustSnapshot(t, c, "web"); got.DisplayName != "新名称" || got.PID > 0 {
		t.Errorf("state = %+v", got)
	}
	requireNoError(t, c.StartProcess(testCtx(t, waitLimit), "web"))
	if !mustSnapshot(t, c, "web").Ready() {
		t.Error("the process cannot be started after the interrupted reload")
	}
	runner.graceful = nil
}

// 从配置中删除一个停不掉的进程：它不再受管理，结果必须说明实例可能还在运行。
func TestReloadReportsRemovedProcessThatMayStillRun(t *testing.T) {
	runner := newFakeRunner()
	runner.terminate = func(string) error { return errors.New("拒绝访问") }
	c := fakeController(t, runner, nil, fakeSpec("stuck"), fakeSpec("keeper"))
	c.supervisors["stuck"].closeBudget = 200 * time.Millisecond
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	results, err := c.Reload(testCtx(t, 30*time.Second), []config.ProcessSpec{fakeSpec("keeper")})
	requireNoError(t, err)
	result := reloadByName(t, results)["stuck"]
	if result.Action != ReloadRemoved || result.Err == nil || !strings.Contains(result.Err.Error(), "未能确认其实例已退出") {
		t.Errorf("result = %+v", result)
	}
	if _, ok := c.Snapshot("stuck"); ok {
		t.Error("the removed process is still managed")
	}
	runner.exit("stuck", 0)
}

// 状态查询不经过操作锁；重载替换进程集合时并发的查询不能崩溃，也不能看到残缺的集合。
func TestReloadIsSafeWithConcurrentSnapshots(t *testing.T) {
	base := supervisorTestSpec(t, "base", "sleep")
	base.Enabled = false
	controller, ctx := startedController(t, base)

	stop := make(chan struct{})
	var readers sync.WaitGroup
	var inconsistent atomic.Int32
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snapshots := controller.Snapshots()
				if len(snapshots) < 1 || len(snapshots) > 2 {
					inconsistent.Add(1)
				}
				controller.Snapshot("extra")
			}
		}()
	}
	extra := supervisorTestSpec(t, "extra", "sleep")
	extra.Enabled = false
	for round := 0; round < 60; round++ {
		specs := []config.ProcessSpec{base}
		if round%2 == 0 {
			candidate := extra.Clone()
			candidate.Priority = round // 每次都不同，交替经历新增、删除
			specs = append(specs, candidate)
		}
		if _, err := controller.Reload(ctx, specs); err != nil {
			close(stop)
			readers.Wait()
			t.Fatalf("round %d: %v", round, err)
		}
	}
	close(stop)
	readers.Wait()
	if inconsistent.Load() > 0 {
		t.Fatalf("concurrent readers saw an inconsistent process set %d times", inconsistent.Load())
	}
}

// 被删除的进程之后不再有人管：它的上一实例留下的进程必须在重载时一并终止。
func TestReloadTerminatesLeftoversOfRemovedProcess(t *testing.T) {
	wrapper, pidFile := orphanSpec(t, "wrapper")
	wrapper.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"
	keeper := supervisorTestSpec(t, "keeper", "sleep")
	controller, ctx := startedController(t, wrapper, keeper)
	waitSnapshot(t, controller.supervisors["wrapper"], 10*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseStopped && snapshot.PID <= 0
	})
	child := readChildPid(t, pidFile)
	if !model.IsPidAlive(child) {
		t.Fatal("test setup: the wrapper's child should still be running")
	}

	results, err := controller.Reload(ctx, []config.ProcessSpec{keeper})
	if err != nil {
		t.Fatal(err)
	}
	if result := reloadByName(t, results)["wrapper"]; result.Action != ReloadRemoved || result.Err != nil {
		t.Fatalf("reload result = %+v", result)
	}
	if !waitPidGone(child, 5*time.Second) {
		t.Fatalf("child %d of the removed process is still running and no longer managed by anyone", child)
	}
}

// 变更但保持停止的进程：上一实例留下的进程照旧只在下次启动前终止，重载本身不动它们。
func TestReloadCarriesLeftoversOfChangedProcessUntilNextStart(t *testing.T) {
	wrapper, pidFile := orphanSpec(t, "wrapper")
	wrapper.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"
	keeper := supervisorTestSpec(t, "keeper", "sleep")
	controller, ctx := startedController(t, wrapper, keeper)
	waitSnapshot(t, controller.supervisors["wrapper"], 10*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Phase == PhaseStopped && snapshot.PID <= 0
	})
	child := readChildPid(t, pidFile)

	longRunning := wrapper.Clone()
	longRunning.Exec.Environment["GO_HELPER_ACTION"] = "sleep"
	results, err := controller.Reload(ctx, []config.ProcessSpec{longRunning, keeper})
	if err != nil {
		t.Fatal(err)
	}
	if result := reloadByName(t, results)["wrapper"]; result.Action != ReloadChanged || result.Started || result.Err != nil {
		t.Fatalf("reload result = %+v", result)
	}
	time.Sleep(300 * time.Millisecond)
	if !model.IsPidAlive(child) {
		t.Fatal("reload terminated the leftover child although the changed process was not restarted")
	}

	if err := controller.StartProcess(ctx, "wrapper"); err != nil {
		t.Fatal(err)
	}
	if !waitPidGone(child, 5*time.Second) {
		t.Fatalf("leftover child %d survived the next start of the changed process", child)
	}
	if !mustSnapshot(t, controller, "wrapper").Ready() {
		t.Fatalf("changed process did not start: %+v", mustSnapshot(t, controller, "wrapper"))
	}
}

// unkillableRunner 启动真实进程，但交给 supervisor 一个指向不存在 PID 的句柄并拒绝终止：
// 对 supervisor 来说，这个实例既停不掉也杀不掉。
type unkillableRunner struct {
	base    ProcessRunner
	realPID atomic.Int32
}

// 远大于任何平台实际会分配的 PID，对它发出的终止请求不会命中任何进程。
const nonexistentPID = 2147483600

func (r *unkillableRunner) Start(spec config.ProcessSpec, generation uint64) (*ProcessHandle, error) {
	handle, err := r.base.Start(spec, generation)
	if err != nil {
		return nil, err
	}
	r.realPID.Store(int32(handle.PID))
	handle.PID = nonexistentPID
	return handle, nil
}

func (r *unkillableRunner) Terminate(context.Context, config.ProcessSpec, *ProcessHandle) error {
	return errors.New("拒绝终止")
}

// 旧实例无法确认退出时不能启动新实例：两个实例会争抢端口和文件。新配置照常生效，失败体现在结果里。
func TestReloadDoesNotStartReplacementWhileOldInstanceMayStillRun(t *testing.T) {
	stuck := supervisorTestSpec(t, "stuck", "sleep")
	dependent := supervisorTestSpec(t, "dependent", "sleep")
	controller, err := NewController([]config.ProcessSpec{stuck, dependent}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := controller.supervisors["stuck"].Close(ctx); err != nil {
		t.Fatal(err)
	}
	runner := &unkillableRunner{base: NewOSProcessRunner()}
	unkillable := NewProcessSupervisor(stuck, runner, nil, nil)
	unkillable.terminateGrace = 20 * time.Millisecond
	unkillable.closeBudget = 300 * time.Millisecond
	controller.supervisors["stuck"] = unkillable
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		controller.Shutdown(shutdownCtx)
		if pid := int(runner.realPID.Load()); pid > 0 {
			forceKillProcess(pid)
			waitPidGone(pid, 5*time.Second)
		}
	})
	for _, result := range controller.StartAll(ctx) {
		if result.Err != nil {
			t.Fatalf("start %s: %v", result.Name, result.Err)
		}
	}
	dependentBefore := mustSnapshot(t, controller, "dependent")

	// dependent 这次改为依赖 stuck：stuck 不能启动，dependent 也不该被拉起来。
	dependentChanged := dependent.Clone()
	dependentChanged.Dependencies = []string{"stuck"}
	results, err := controller.Reload(ctx, []config.ProcessSpec{revised(stuck), dependentChanged})
	if err != nil {
		t.Fatalf("configuration is valid, the reload itself must be applied: %v", err)
	}
	byName := reloadByName(t, results)
	if result := byName["stuck"]; result.Action != ReloadChanged || result.Started || result.Err == nil {
		t.Fatalf("reload result for stuck = %+v, want a failure without start", result)
	}
	if result := byName["dependent"]; result.Started || result.Err == nil {
		t.Fatalf("reload result for dependent = %+v, want a dependency failure", result)
	}
	if !model.IsPidAlive(int(runner.realPID.Load())) {
		t.Fatal("test setup: the old instance should still be running")
	}
	snapshot := mustSnapshot(t, controller, "stuck")
	if snapshot.Generation != 0 || snapshot.PID > 0 {
		t.Fatalf("a replacement instance was started next to the old one: %+v", snapshot)
	}
	if revision := controller.supervisors["stuck"].Spec().Exec.Environment["GO_HELPER_REVISION"]; revision != "2" {
		t.Fatalf("new configuration was not applied: revision %q", revision)
	}
	if !waitPidGone(dependentBefore.PID, 5*time.Second) {
		t.Fatal("old instance of dependent should have been stopped")
	}
	if after := mustSnapshot(t, controller, "dependent"); after.PID > 0 {
		t.Fatalf("dependent was started although its dependency could not start: %+v", after)
	}
}
