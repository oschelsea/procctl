package process

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"procctl/config"
)

// 本文件验证关闭、取消与仍在进行中的启动、重载之间的配合。

// gatedHealth 让 id 对应的进程一直通不过健康检查，直到测试结束；FailureThreshold 足够大，不会触发重启。
func gatedHealth(id string) config.HealthSpec {
	health := fakeHealth(id)
	health.FailureThreshold = 1 << 30
	return health
}

func waitStarted(t *testing.T, runner *fakeRunner, name string) {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); !runner.started(name); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s was not started: %s", name, runner.log())
		}
	}
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func operationErrors(results []ProcessOperationResult) error {
	var errs []error
	for _, result := range results {
		errs = append(errs, result.Err)
	}
	return errors.Join(errs...)
}

// 关闭必须立即打断正在等待依赖就绪的启动，不论它由谁发起：交互 Shell 中的命令没有 RPC 上下文可以取消。
// 否则关闭要等到启动超时，预算随之耗尽，所有受管进程都会被跳过优雅停止、直接强制终止。
func TestShutdownInterruptsStartsWaitingForReadiness(t *testing.T) {
	db, web := fakeSpec("db"), fakeSpec("web", "db")
	db.Health = gatedHealth("db")
	idle := func(spec config.ProcessSpec) config.ProcessSpec { spec.AutoStart = false; return spec }
	for name, operation := range map[string]func(context.Context, *Controller) error{
		"start":   func(ctx context.Context, c *Controller) error { return c.StartProcess(ctx, "web") },
		"restart": func(ctx context.Context, c *Controller) error { return c.RestartProcess(ctx, "web") },
		"start all": func(ctx context.Context, c *Controller) error {
			return operationErrors(c.StartAll(ctx))
		},
		"reload": func(ctx context.Context, c *Controller) error {
			results, err := c.Reload(ctx, []config.ProcessSpec{fakeSpec("other"), db, web})
			for _, result := range results {
				err = errors.Join(err, result.Err)
			}
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			specs := []config.ProcessSpec{fakeSpec("other"), db, web}
			if name == "reload" { // 重载时 db、web 才变为自动启动
				specs = []config.ProcessSpec{fakeSpec("other"), idle(db), idle(web)}
			}
			c := fakeController(t, runner, probeFunc(func(config.HealthSpec) error { return errFakeStart }), specs...)
			requireNoError(t, c.StartProcess(testCtx(t, waitLimit), "other"))
			done := make(chan error, 1)
			go func() { done <- operation(testCtx(t, 2*waitLimit), c) }()
			waitStarted(t, runner, "db")

			began := time.Now()
			requireAllOK(t, c.Shutdown(testCtx(t, waitLimit)))
			if elapsed := time.Since(began); elapsed > 3*time.Second {
				t.Errorf("shutdown waited %s for the pending start", elapsed)
			}
			if err := <-done; !errors.Is(err, errShuttingDown) {
				t.Errorf("interrupted operation returned %v, want %v", err, errShuttingDown)
			}
			// 正常停止而不是强制终止；依赖 db 的 web 从未启动。
			if log := runner.log(); !strings.Contains(log, "stop db") || !strings.Contains(log, "stop other") || runner.started("web") {
				t.Errorf("events = %q", log)
			}
		})
	}
}

// 重启先拉起依赖，再停止目标进程。拉起依赖期间关闭开始时，不能再去停止并重新启动目标进程。
func TestRestartLeavesTargetAloneOnceShutdownBegins(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("web", "db"))
	ctx := testCtx(t, waitLimit)
	requireAllOK(t, c.StartAll(ctx))
	requireNoError(t, c.StopProcess(ctx, "db"))
	runner.resetLog()
	runner.onStart = func(string, uint64) (int, bool) { c.BeginShutdown(); return 0, false }
	if err := c.RestartProcess(ctx, "web"); !errors.Is(err, errShuttingDown) {
		t.Errorf("restart = %v, want %v", err, errShuttingDown)
	}
	if log := runner.log(); log != "start db" {
		t.Errorf("events = %q, want only the dependency to be started", log)
	}
	if got := mustSnapshot(t, c, "web"); got.Phase != PhaseRunning || got.Generation != 1 {
		t.Errorf("web = %+v", got)
	}
}

// 调用方的截止时间与取消照常生效，返回的错误能区分两者。
func TestStartStillHonorsCallerContext(t *testing.T) {
	db := fakeSpec("db")
	db.Health = gatedHealth("db")
	c := fakeController(t, newFakeRunner(), probeFunc(func(config.HealthSpec) error { return errFakeStart }), db, fakeSpec("web", "db"))
	if err := c.StartProcess(testCtx(t, 50*time.Millisecond), "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("after the deadline: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if err := c.StartProcess(ctx, "web"); !errors.Is(err, context.Canceled) {
		t.Errorf("after cancellation: %v", err)
	}
	if c.IsShuttingDown() {
		t.Error("a canceled start must not affect the controller")
	}
}

// procctl stop 会取消进行中的 reload 请求。此时旧实例可能正在优雅退出（执行 shutdown.command 等），
// 取消不能把它变成强制终止；停止完成后也不再启动新实例。
func TestCanceledReloadStillStopsGracefully(t *testing.T) {
	runner := newFakeRunner()
	stopping, release := make(chan struct{}), make(chan struct{})
	runner.graceful = func(ctx context.Context, name string) error {
		close(stopping)
		select {
		case <-release:
			runner.record("%s stopped gracefully", name)
		case <-ctx.Done():
			runner.record("%s killed", name)
		}
		return nil
	}
	c := fakeController(t, runner, nil, fakeSpec("db"))
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	changed := fakeSpec("db")
	changed.Priority = 9
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		results []ReloadResult
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := c.Reload(ctx, []config.ProcessSpec{changed})
		done <- outcome{results, err}
	}()
	<-stopping
	cancel()
	select {
	case got := <-done:
		t.Errorf("reload gave up on the graceful stop: %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	select {
	case got := <-done:
		if got.err != nil || len(got.results) != 1 || got.results[0].Started || !errors.Is(got.results[0].Err, context.Canceled) {
			t.Errorf("reload = %+v", got)
		}
	case <-time.After(waitLimit):
		t.Fatal("reload did not finish")
	}
	if log := runner.log(); log != "start db, stop db, db stopped gracefully" {
		t.Errorf("events = %q", log)
	}
}

func TestWithoutCancelKeepsDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	detached, release := withoutCancel(parent)
	defer release()
	cancel()
	if detached.Err() != nil {
		t.Fatal("cancellation was propagated")
	}
	want, _ := parent.Deadline()
	if got, ok := detached.Deadline(); !ok || !got.Equal(want) {
		t.Fatalf("deadline = %v %v, want %v", got, ok, want)
	}
	<-detached.Done()
	if !errors.Is(detached.Err(), context.DeadlineExceeded) {
		t.Errorf("err = %v", detached.Err())
	}
	unlimited, release := withoutCancel(context.Background())
	release()
	if _, ok := unlimited.Deadline(); ok || unlimited.Err() == nil {
		t.Error("a context without deadline should stay without one and be released by its cancel function")
	}
}

// 版本占位符没有找到匹配文件的配置多半起不来：不能为它停掉正在运行的实例。
func TestReloadRefusesUnresolvedVersionForRunningProcess(t *testing.T) {
	const pattern = "app-${LATEST_SEMANTIC_VERSION}.jar"
	resolved, unresolved := fakeSpec("web"), fakeSpec("web")
	resolved.Exec.Args = []string{"-jar", "app-1.0.0.jar"}
	unresolved.Exec.Args = []string{"-jar", pattern}
	revised := unresolved.Clone()
	revised.Priority = 5
	disabled := unresolved.Clone()
	disabled.Enabled = false
	withUnresolvedEnv := func(spec config.ProcessSpec) config.ProcessSpec {
		spec = spec.Clone()
		spec.Exec.Environment = map[string]string{"CONF": "conf-${LATEST_SEMANTIC_VERSION}.d"}
		return spec
	}
	for name, tc := range map[string]struct {
		before, after config.ProcessSpec
		running       bool
		refused       bool
		log           string
	}{
		"running":                   {resolved, unresolved, true, true, "start web"},
		"stopped":                   {resolved, unresolved, false, false, ""},
		"already unresolved":        {unresolved, revised, true, false, "start web, stop web, start web"},
		"another field unresolved":  {withUnresolvedEnv(resolved), withUnresolvedEnv(unresolved), true, true, "start web"},
		"disabled at the same time": {resolved, disabled, true, false, "start web, stop web"},
		"resolved again":            {unresolved, resolved, true, false, "start web, stop web, start web"},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			c := fakeController(t, runner, nil, tc.before, fakeSpec("other"))
			ctx := testCtx(t, waitLimit)
			if tc.running {
				requireNoError(t, c.StartProcess(ctx, "web"))
			}
			// other 同时被删除：整体拒绝时它也不能受影响。
			results, err := c.Reload(ctx, []config.ProcessSpec{tc.after})
			if (err != nil) != tc.refused {
				t.Fatalf("reload = %+v, %v; want refused = %v", results, err, tc.refused)
			}
			if tc.refused {
				if !strings.Contains(err.Error(), "web") || !strings.Contains(err.Error(), pattern) {
					t.Errorf("error should name the process and the text: %v", err)
				}
				if got := managedNames(c); got != "other,web" {
					t.Errorf("managed processes = %s", got)
				}
			}
			if log := runner.log(); log != tc.log {
				t.Errorf("events = %q, want %q", log, tc.log)
			}
		})
	}
}

// 健康检查失败要求重启，但旧实例没能停下来（STOP_FAILED）。它之后自行退出时——即使退出码为 0——
// 仍要完成这次重启。期间执行的 start、restart 会报告失败，但要的同样是一个新实例，不能反而取消这次重启；
// 只有明确停止过的除外。
func TestRestartResumesWhenInstanceExitsAfterFailedStop(t *testing.T) {
	failNow := func(<-chan struct{}) error { return errFakeStart }
	hang := func(release <-chan struct{}) error { <-release; return errFakeStart }
	type operation = func(*ProcessSupervisor, context.Context) error
	for name, tc := range map[string]struct {
		terminate func(release <-chan struct{}) error
		healthy   bool // 不经过健康检查，由 then 自己造成 STOP_FAILED
		then      operation
		stopped   bool
	}{
		"termination error":         {terminate: failNow},
		"termination timeout":       {terminate: hang},
		"started since":             {terminate: failNow, then: (*ProcessSupervisor).Start},
		"restarted since":           {terminate: failNow, then: (*ProcessSupervisor).Restart},
		"manual restart only":       {terminate: failNow, healthy: true, then: (*ProcessSupervisor).Restart},
		"stopped by the user since": {terminate: failNow, then: (*ProcessSupervisor).Stop, stopped: true},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			release := make(chan struct{})
			defer close(release)
			runner.terminate = func(string) error { return tc.terminate(release) }
			spec := fakeSpec("web")
			if !tc.healthy {
				spec.Health = fakeHealth("web")
			}
			spec.Shutdown.Timeout = 20 * time.Millisecond
			var recovered atomic.Bool // 只让第一个实例不健康，否则新实例又会被要求重启
			s := fakeSupervisor(t, spec, runner, probeFunc(func(config.HealthSpec) error {
				if recovered.Load() {
					return nil
				}
				return errFakeStart
			}))
			s.terminateGrace = 20 * time.Millisecond
			requireNoError(t, s.Start(testCtx(t, waitLimit)))
			if !tc.healthy {
				waitSnapshot(t, s, waitLimit, inPhase(PhaseStopFailed))
			}
			if tc.then != nil {
				if err := tc.then(s, testCtx(t, waitLimit)); err == nil {
					t.Fatal("the operation should report that the old instance is still running")
				}
			}
			waitSnapshot(t, s, waitLimit, inPhase(PhaseStopFailed))
			recovered.Store(true)
			runner.exit("web", 0)
			if tc.stopped {
				waitSnapshot(t, s, waitLimit, inPhase(PhaseStopped))
				time.Sleep(50 * time.Millisecond) // 超过退避时长
				if log := runner.log(); strings.Count(log, "start web") != 1 || s.Snapshot().DesiredState != DesiredDown {
					t.Errorf("a stopped process was restarted: %s", log)
				}
				return
			}
			got := waitSnapshot(t, s, waitLimit, func(snapshot ProcessSnapshot) bool { return snapshot.Generation == 2 })
			if got.RestartCount != 1 || got.DesiredState != DesiredUp {
				t.Errorf("state after the restart = %+v", got)
			}
		})
	}
}

// slowStops 让各进程的优雅停止一直等到 finish 被调用；被中断的记为 killed。
type slowStops struct {
	runner *fakeRunner
	mu     sync.Mutex
	gates  map[string]chan struct{}
}

func newSlowStops(runner *fakeRunner, names ...string) *slowStops {
	s := &slowStops{runner: runner, gates: map[string]chan struct{}{}}
	for _, name := range names {
		s.gates[name] = make(chan struct{})
	}
	runner.graceful = func(ctx context.Context, name string) error {
		s.mu.Lock()
		gate := s.gates[name]
		s.mu.Unlock()
		if gate == nil {
			return nil
		}
		select {
		case <-gate:
			runner.record("%s done", name)
		case <-ctx.Done():
			runner.record("%s killed", name)
		}
		return nil
	}
	return s
}

func (s *slowStops) finish(name string) { close(s.gates[name]) }

func waitLog(t *testing.T, runner *fakeRunner, fragment string) {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); !strings.Contains(runner.log(), fragment); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("events lack %q: %s", fragment, runner.log())
		}
	}
}

// 重载和停止都可能要等一个实例优雅退出，期间占着操作门。关闭开始后它们必须立即让位：
// 关闭流程马上开始停止其余进程，而不是排队等到预算耗尽、再把它们全部强制终止。
// 正在停止的实例不受影响，继续优雅退出。
func TestShutdownTakesOverPendingStops(t *testing.T) {
	changed := fakeSpec("db")
	changed.Priority = 9
	specs := []config.ProcessSpec{fakeSpec("db"), fakeSpec("web")}
	for name, operation := range map[string]func(context.Context, *Controller) error{
		"stop": func(ctx context.Context, c *Controller) error { return c.StopProcess(ctx, "db") },
		"reload": func(ctx context.Context, c *Controller) error {
			_, err := c.Reload(ctx, []config.ProcessSpec{changed, specs[1]})
			return err
		},
		"reload removing it": func(ctx context.Context, c *Controller) error {
			_, err := c.Reload(ctx, []config.ProcessSpec{specs[1]})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			stops := newSlowStops(runner, "db", "web")
			c := fakeController(t, runner, nil, specs...)
			requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
			runner.resetLog()
			interrupted := make(chan error, 1)
			go func() { interrupted <- operation(testCtx(t, 2*waitLimit), c) }()
			waitLog(t, runner, "stop db")

			finished := make(chan []ProcessOperationResult, 1)
			go func() { finished <- c.Shutdown(testCtx(t, waitLimit)) }()
			if err := <-interrupted; !errors.Is(err, errShuttingDown) && !errors.Is(err, errStopHandedOver) {
				t.Errorf("interrupted operation returned %v", err)
			}
			waitLog(t, runner, "stop web") // db 仍在停止
			stops.finish("web")
			waitLog(t, runner, "web done")
			stops.finish("db")
			requireAllOK(t, <-finished)
			if log := runner.log(); log != "stop db, stop web, web done, db done" {
				t.Errorf("events = %q", log)
			}
			if got := managedNames(c); got != "db,web" {
				t.Errorf("an aborted reload must not take effect: %s", got)
			}
		})
	}
}

// 重载已停完上层、还在停下层时开始关闭：已经停下的不再启动，依赖图保持原样，关闭照常完成。
func TestShutdownAfterPartialReload(t *testing.T) {
	runner := newFakeRunner()
	stops := newSlowStops(runner, "db")
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("web", "db"), fakeSpec("other"))
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	runner.resetLog()
	// 新配置把依赖关系反了过来：若只有一部分生效，新旧混在一起就会成环，关闭时漏掉它们。
	reversed := []config.ProcessSpec{fakeSpec("db", "web"), fakeSpec("web")}
	done := make(chan error, 1)
	go func() { _, err := c.Reload(testCtx(t, waitLimit), reversed); done <- err }()
	waitLog(t, runner, "stop db")
	finished := make(chan []ProcessOperationResult, 1)
	go func() { finished <- c.Shutdown(testCtx(t, waitLimit)) }()
	if err := <-done; !errors.Is(err, errShuttingDown) {
		t.Errorf("reload = %v", err)
	}
	stops.finish("db")
	requireAllOK(t, <-finished)
	log := runner.log()
	for _, event := range []string{"stop web", "stop db", "db done", "stop other"} {
		if strings.Count(log, event) != 1 {
			t.Errorf("%q should happen exactly once: %s", event, log)
		}
	}
	if strings.Contains(log, "start") || strings.Contains(log, "killed") || managedNames(c) != "db,other,web" {
		t.Errorf("events = %q, managed = %s", log, managedNames(c))
	}
}

// stop-all 等待上层退出时被取消（关闭流程开始，或请求超时）：不能去停它们仍在依赖的下层。
func TestCanceledStopAllKeepsDependencyOrder(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		for range 10 { // 旧实现有一半概率出错
			runner := newFakeRunner()
			stops := newSlowStops(runner, "web")
			c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("web", "db"))
			requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
			ctx, cancel := context.WithCancel(testCtx(t, waitLimit))
			done := make(chan error, 1)
			go func() { done <- operationErrors(c.StopAll(ctx)) }()
			waitLog(t, runner, "stop web")
			if shutdown {
				c.BeginShutdown()
			} else {
				cancel()
			}
			err := <-done
			cancel()
			if want := map[bool]error{false: context.Canceled, true: errStopHandedOver}[shutdown]; !errors.Is(err, want) {
				t.Errorf("stop-all = %v, want %v", err, want)
			}
			if log := runner.log(); strings.Contains(log, "stop db") {
				t.Fatalf("db was stopped while web was still running: %s", log)
			}
			stops.finish("web")
			requireAllOK(t, c.Shutdown(testCtx(t, waitLimit)))
			if log := runner.log(); !strings.HasSuffix(log, "stop web, web done, stop db") {
				t.Fatalf("events = %q", log)
			}
		}
	}
}

// 关闭按依赖逐层进行，下层在上层停完之前还没有收到停止请求。这段时间里它不论以何种方式退出，
// 都不能再启动新实例：正在进行的重启、崩溃后的自动重启、已经到期的退避。
func TestNothingStartsOnceShutdownBegins(t *testing.T) {
	restarting := func(t *testing.T, c *Controller, runner *fakeRunner, stops *slowStops) (exit func()) {
		done := make(chan error, 1)
		go func() { done <- c.RestartProcess(testCtx(t, waitLimit), "db") }()
		waitLog(t, runner, "stop db")
		return func() {
			if err := <-done; !errors.Is(err, errShuttingDown) {
				t.Errorf("restart = %v", err)
			}
			stops.finish("db")
			waitLog(t, runner, "db done")
		}
	}
	for name, prepare := range map[string]func(*testing.T, *Controller, *fakeRunner, *slowStops) func(){
		"restart in progress": restarting,
		"crash": func(_ *testing.T, _ *Controller, runner *fakeRunner, _ *slowStops) func() {
			return func() { runner.exit("db", 3) }
		},
		"backoff": func(t *testing.T, c *Controller, runner *fakeRunner, _ *slowStops) func() {
			runner.exit("db", 3)
			waitSnapshot(t, c.supervisors["db"], waitLimit, inPhase(PhaseBackoff))
			return func() {}
		},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			stops := newSlowStops(runner, "db", "web")
			db := fakeSpec("db")
			db.Restart.InitialDelay, db.Restart.MaxDelay = 100*time.Millisecond, 100*time.Millisecond
			c := fakeController(t, runner, nil, db, fakeSpec("web", "db"))
			requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
			exit := prepare(t, c, runner, stops)
			finished := make(chan []ProcessOperationResult, 1)
			go func() { finished <- c.Shutdown(testCtx(t, waitLimit)) }()
			waitLog(t, runner, "stop web")
			exit()
			got := waitSnapshot(t, c.supervisors["db"], waitLimit, inPhase(PhaseStopped))
			if got.DesiredState != DesiredDown || got.PID > 0 {
				t.Errorf("db = %+v", got)
			}
			time.Sleep(150 * time.Millisecond) // 超过退避时长
			stops.finish("web")
			requireAllOK(t, <-finished)
			if log := runner.log(); strings.Count(log, "start db") != 1 || strings.Contains(log, "killed") {
				t.Errorf("events = %q", log)
			}
		})
	}
}

// 重载不能启动新实例时，只有真正没启动的才算失败；作为依赖被选中、本来就在运行的进程不受影响。
func TestAbortedReloadDoesNotBlameRunningDependency(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("web", "db"))
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	changed := fakeSpec("web", "db")
	changed.Priority = 9
	ctx, cancel := context.WithCancel(testCtx(t, waitLimit))
	runner.graceful = func(context.Context, string) error { cancel(); return nil }
	results, err := c.Reload(ctx, []config.ProcessSpec{fakeSpec("db"), changed})
	requireNoError(t, err)
	if len(results) != 2 || results[0].Name != "db" || results[0].Err != nil || results[1].Err == nil {
		t.Errorf("results = %+v", results)
	}
	if got := mustSnapshot(t, c, "db"); got.Phase != PhaseRunning {
		t.Errorf("db = %+v", got)
	}
}

// 重载按旧依赖图的逆序停止、按新依赖图的顺序启动；依赖变更进程的其他进程不被连带重启。
func TestReloadOrderAndUntouchedDependents(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("api", "db"), fakeSpec("web", "api"))
	requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
	runner.resetLog()
	revise := func(spec config.ProcessSpec) config.ProcessSpec { spec.Priority++; return spec }
	reload := func(specs ...config.ProcessSpec) map[string]ReloadResult {
		t.Helper()
		results, err := c.Reload(testCtx(t, waitLimit), specs)
		requireNoError(t, err)
		byName := map[string]ReloadResult{}
		for _, result := range results {
			requireNoError(t, result.Err)
			byName[result.Name] = result
		}
		return byName
	}
	db, api, web := revise(fakeSpec("db")), revise(fakeSpec("api", "db")), fakeSpec("web", "api")
	results := reload(db, api, web)
	if log := runner.log(); log != "stop api, stop db, start db, start api" {
		t.Errorf("events = %q", log)
	}
	if got := mustSnapshot(t, c, "web"); results["web"].Action != ReloadUnchanged || results["web"].Started || got.Generation != 1 || got.Phase != PhaseRunning {
		t.Errorf("web = %+v, %+v", results["web"], got)
	}
	runner.resetLog()
	reload(revise(db), api, web)
	if log := runner.log(); log != "stop db, start db" {
		t.Errorf("events = %q", log)
	}
}
