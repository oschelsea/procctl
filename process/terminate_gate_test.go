package process

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

// ignoredShutdownSpec 返回一个长驻实例：它的 shutdown.command 能正常运行并成功结束，但实例并不理会。
func ignoredShutdownSpec(t *testing.T, name string, timeout time.Duration) config.ProcessSpec {
	t.Helper()
	spec := supervisorTestSpec(t, name, "sleep")
	// -test.run=^$ 不匹配任何测试：命令立即以 0 退出，相当于“关闭请求已发出”。
	spec.Shutdown = config.ShutdownSpec{Command: helperExe(t), Args: []string{"-test.run=^$"}, Timeout: timeout}
	return spec
}

// shutdown.command 成功执行、实例却没有在 shutdown.timeout 内退出：优雅时长已经用完，
// 不能无限期等下去，也不能再给一整个 shutdown.timeout——发出终止信号后只保留固定的短宽限，然后强制终止。
func TestTerminateEscalatesWhenInstanceIgnoresShutdownCommand(t *testing.T) {
	const timeout = 800 * time.Millisecond
	spec := ignoredShutdownSpec(t, "ignores-shutdown-command", timeout)
	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	requireNoError(t, err)
	t.Cleanup(func() { killProcessTree(newTreeMember(handle.PID)) })

	started := time.Now()
	requireNoError(t, runner.Terminate(testCtx(t, 60*time.Second), spec, handle))
	elapsed := time.Since(started)
	if !handleExited(handle) {
		t.Fatal("instance survived Terminate")
	}
	if elapsed < timeout {
		t.Errorf("Terminate took %s: the instance was not given shutdown.timeout (%s) to exit on its own", elapsed, timeout)
	}
	// 上限 = 优雅时长 + 信号宽限 + 强制终止与确认的余量；再等一个 shutdown.timeout 就会超出。
	if limit := timeout + postCommandSignalGrace + 10*time.Second; elapsed > limit {
		t.Errorf("Terminate took %s, want less than %s", elapsed, limit)
	}
	if exit := handle.Wait(); exit.Code == 0 {
		t.Errorf("the instance was expected to be terminated, exit = %+v", exit)
	}
}

// shutdown.command 之后等待实例退出期间调用方放弃（控制器关闭、请求超时）：立即返回调用方的错误，
// 不把剩余的 shutdown.timeout 等完。
func TestTerminateStopsWaitingAfterShutdownCommandWhenCanceled(t *testing.T) {
	spec := ignoredShutdownSpec(t, "canceled-after-shutdown-command", 5*time.Minute)
	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	requireNoError(t, err)
	t.Cleanup(func() { killProcessTree(newTreeMember(handle.PID)) })

	for name, tc := range map[string]struct {
		ctx  func() (context.Context, context.CancelFunc)
		want error
	}{
		"canceled": {func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		}, context.Canceled},
		"deadline": {func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Second)
		}, context.DeadlineExceeded},
		"already canceled": {func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, context.Canceled},
	} {
		ctx, cancel := tc.ctx()
		started := time.Now()
		err := runner.Terminate(ctx, spec, handle)
		cancel()
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: Terminate = %v, want %v", name, err, tc.want)
		}
		if elapsed := time.Since(started); elapsed > 20*time.Second {
			t.Errorf("%s: Terminate kept waiting for %s after the caller gave up", name, elapsed)
		}
	}
	// 放弃等待不等于强制终止：实例仍在运行，由调用方决定后续处置。
	if handleExited(handle) {
		t.Error("the instance was terminated although the caller only stopped waiting")
	}
}

// Reserve 占住操作门：释放之前启停、全部停止都排队等待（各自受调用方的截止时间约束），释放后照常执行。
// 释放函数可以重复调用。
func TestReserveHoldsOperationsUntilReleased(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("web", "db"))
	release := c.Reserve()
	if err := c.StartProcess(testCtx(t, 50*time.Millisecond), "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("start while reserved = %v", err)
	}
	if err := c.StopProcess(testCtx(t, 50*time.Millisecond), "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stop while reserved = %v", err)
	}
	if err := c.RestartProcess(testCtx(t, 50*time.Millisecond), "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("restart while reserved = %v", err)
	}
	if results := c.StopAll(testCtx(t, 50*time.Millisecond)); len(results) != 1 || results[0].Name != "*" || !errors.Is(results[0].Err, context.DeadlineExceeded) {
		t.Errorf("stop-all while reserved = %+v", results)
	}
	if log := runner.log(); log != "" {
		t.Fatalf("operations ran while the gate was reserved: %s", log)
	}
	// 查询不经过操作门。
	if got := mustSnapshot(t, c, "web"); got.Phase != PhaseStopped {
		t.Errorf("web = %+v", got)
	}

	// 排队中的操作在释放后继续执行。
	queued := make(chan error, 1)
	go func() { queued <- c.StartProcess(testCtx(t, waitLimit), "web") }()
	select {
	case err := <-queued:
		t.Fatalf("start did not wait for the reservation: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	release()
	requireNoError(t, <-queued)
	if log := runner.log(); log != "start db, start web" {
		t.Errorf("events = %q", log)
	}
	// 重复释放没有多放出一个名额：再次预留仍然独占。
	second := c.Reserve()
	if err := c.StopProcess(testCtx(t, 50*time.Millisecond), "web"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("stop during the second reservation = %v", err)
	}
	second()
	requireNoError(t, c.StopProcess(testCtx(t, waitLimit), "web"))
}

// 启动一个带依赖链的进程时关闭流程开始：链上尚未启动的进程一个也不再拉起，目标进程不停留在“等待依赖”。
func TestStartLeavesRestOfDependencyChainDownOnceShutdownBegins(t *testing.T) {
	runner := newFakeRunner()
	c := fakeController(t, runner, nil, fakeSpec("db"), fakeSpec("cache", "db"), fakeSpec("web", "cache"))
	runner.onStart = func(string, uint64) (int, bool) { c.BeginShutdown(); return 0, false }
	err := c.StartProcess(testCtx(t, waitLimit), "web")
	if err == nil {
		t.Fatal("start succeeded although shutdown began")
	}
	if log := runner.log(); strings.Contains(log, "start cache") || strings.Contains(log, "start web") {
		t.Errorf("processes were launched after shutdown began: %s", log)
	}
	for _, name := range []string{"cache", "web"} {
		if got := mustSnapshot(t, c, name); got.Phase == PhaseWaitingDependency || got.Phase == PhaseRunning || got.Phase == PhaseStarting {
			t.Errorf("%s = %+v", name, got)
		}
	}
}
