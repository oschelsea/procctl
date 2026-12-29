package process

import (
	"context"
	"errors"
	"strings"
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
	for name, tc := range map[string]struct {
		before, after config.ProcessSpec
		running       bool
		refused       bool
		log           string
	}{
		"running":                   {resolved, unresolved, true, true, "start web"},
		"stopped":                   {resolved, unresolved, false, false, ""},
		"already unresolved":        {unresolved, revised, true, false, "start web, stop web, start web"},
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
// 仍要完成这次重启；期间用户明确停止过的除外。
func TestHealthRestartResumesWhenInstanceExitsAfterFailedStop(t *testing.T) {
	for name, tc := range map[string]struct {
		terminate func(release <-chan struct{}) error
		userStop  bool
	}{
		"termination error":         {func(<-chan struct{}) error { return errFakeStart }, false},
		"termination timeout":       {func(release <-chan struct{}) error { <-release; return errFakeStart }, false},
		"stopped by the user since": {func(<-chan struct{}) error { return errFakeStart }, true},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newFakeRunner()
			release := make(chan struct{})
			defer close(release)
			runner.terminate = func(string) error { return tc.terminate(release) }
			spec := fakeSpec("web")
			spec.Health = fakeHealth("web")
			spec.Shutdown.Timeout = 20 * time.Millisecond
			s := fakeSupervisor(t, spec, runner, probeFunc(func(config.HealthSpec) error { return errFakeStart }))
			s.terminateGrace = 20 * time.Millisecond
			requireNoError(t, s.Start(testCtx(t, waitLimit)))
			waitSnapshot(t, s, waitLimit, inPhase(PhaseStopFailed))
			if tc.userStop {
				if err := s.Stop(testCtx(t, waitLimit)); err == nil {
					t.Fatal("stop should report that the instance is still running")
				}
			}
			runner.exit("web", 0)
			if tc.userStop {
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
