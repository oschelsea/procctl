package process

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

// 本文件验证停止流程对整棵进程树负责：主进程先退出、它启动的进程还在运行时，停止不算完成。

// leaderOnlyRunner 的 Terminate 只结束主进程就返回，等价于 shutdown.command 只让主进程退出，
// 或停止请求到达时主进程恰好已经自行退出。terminateErr 非空时什么也不做，直接返回该错误。
type leaderOnlyRunner struct {
	*OSProcessRunner
	terminateErr error
}

func (r leaderOnlyRunner) Terminate(_ context.Context, _ config.ProcessSpec, handle *ProcessHandle) error {
	if r.terminateErr != nil {
		return r.terminateErr
	}
	forceKillProcess(handle.PID)
	<-handle.Done()
	return nil
}

// startTree 启动一个带子进程的实例，返回子进程的 PID。childAction 见 TestHelperProcess。
func startTree(t *testing.T, runner ProcessRunner, childAction string, configure func(*config.ProcessSpec)) (*ProcessSupervisor, *PidRegistry, int) {
	t.Helper()
	spec, pidFile := orphanSpec(t, "tree")
	spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_child"
	spec.Exec.Environment["GO_HELPER_CHILD_ACTION"] = childAction
	if configure != nil {
		configure(&spec)
	}
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	s := NewProcessSupervisor(spec, runner, nil, registry)
	t.Cleanup(func() { _ = s.Close(testCtx(t, 20*time.Second)) })
	if err := s.Start(testCtx(t, 20*time.Second)); err != nil {
		t.Fatal(err)
	}
	return s, registry, waitReportedPid(t, pidFile)
}

// waitReportedPid 等辅助进程写出子进程的 PID。
func waitReportedPid(t *testing.T, pidFile string) int {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if data, err := os.ReadFile(pidFile); err == nil && len(data) > 0 {
			return readChildPid(t, pidFile)
		}
	}
	t.Fatal("child PID was not reported")
	return 0
}

func requireStopped(t *testing.T, s *ProcessSupervisor, registry *PidRegistry, child int) {
	t.Helper()
	if model.IsPidAlive(child) {
		t.Errorf("child %d is still running after stop", child)
	}
	if got := s.Snapshot(); got.Phase != PhaseStopped || got.DesiredState != DesiredDown || got.PID > 0 || got.LastError != "" {
		t.Errorf("state after stop = %+v", got)
	}
	if records := registry.All(); len(records) != 0 {
		t.Errorf("registry after stop = %+v", records)
	}
}

// waitReaping 等到主进程已退出、停止流程正在等它的子进程。
func waitReaping(t *testing.T, s *ProcessSupervisor) {
	t.Helper()
	waitSnapshot(t, s, 10*time.Second, func(got ProcessSnapshot) bool { return got.Phase == PhaseStopping && got.PID <= 0 })
}

// shutdown.command 通常只通知主进程；主进程退出后留下的子进程既占着端口，又已经没有任何登记，必须一并终止。
func TestStopTerminatesChildrenAfterShutdownCommand(t *testing.T) {
	leaderFile, marker := filepath.Join(t.TempDir(), "leader.pid"), filepath.Join(t.TempDir(), "command-ran")
	s, registry, child := startTree(t, nil, "sleep", func(spec *config.ProcessSpec) {
		spec.Shutdown = config.ShutdownSpec{
			Command: helperExe(t), Timeout: 20 * time.Second,
			Args: []string{"-test.run=TestHelperProcess", "--", "stop-reported-child", leaderFile, marker},
		}
	})
	if err := os.WriteFile(leaderFile, []byte(strconv.Itoa(s.Snapshot().PID)), 0o644); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := s.Stop(testCtx(t, 30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Errorf("stop took %s, want about %s after the leader exits", elapsed, leftoverTreeGrace)
	}
	requireStopped(t, s, registry, child)
}

// 收尾窗口内能自行结束的子进程不会被强制终止。
func TestStopLetsChildrenFinishWithinGrace(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "finished")
	s, registry, child := startTree(t, leaderOnlyRunner{}, "outlive_parent", func(spec *config.ProcessSpec) {
		spec.Exec.Environment["GO_HELPER_DELAY"] = "300ms"
		spec.Exec.Environment["GO_HELPER_MARKER_FILE"] = marker
	})
	time.Sleep(300 * time.Millisecond) // 等子进程完成信号设置
	if err := s.Stop(testCtx(t, 20*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the child was killed before it could finish: %v", err)
	}
	requireStopped(t, s, registry, child)
}

// 等待收尾期间登记必须保留：控制器此时崩溃，下次启动才能清理这些进程。
func TestReapingKeepsRegistryRecord(t *testing.T) {
	s, registry, child := startTree(t, leaderOnlyRunner{}, "term_ignore", nil)
	time.Sleep(300 * time.Millisecond)
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(testCtx(t, 20*time.Second)) }()
	waitReaping(t, s)
	record, ok := NewPidRegistry(registry.path).Get("tree")
	recorded := false
	for _, leftover := range record.Leftovers {
		recorded = recorded || leftover.Pid == child
	}
	if !ok || !recorded {
		t.Errorf("record while reaping = %+v (found=%v), want child %d", record, ok, child)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	requireStopped(t, s, registry, child)
}

// 收尾期间到达的操作要排在它之后：新实例不能与旧实例的子进程争抢端口。
func TestOperationsDuringReaping(t *testing.T) {
	for name, operation := range map[string]func(*ProcessSupervisor, context.Context) error{
		"start": (*ProcessSupervisor).Start, "restart": (*ProcessSupervisor).Restart, "stop": (*ProcessSupervisor).Stop,
	} {
		t.Run(name, func(t *testing.T) {
			s, registry, child := startTree(t, leaderOnlyRunner{}, "term_ignore", nil)
			time.Sleep(300 * time.Millisecond)
			ctx := testCtx(t, 30*time.Second)
			stopped := make(chan error, 1)
			go func() { stopped <- s.Stop(ctx) }()
			waitReaping(t, s)
			if err := operation(s, ctx); err != nil {
				t.Fatal(err)
			}
			if model.IsPidAlive(child) {
				t.Errorf("%s completed while child %d of the old instance was still running", name, child)
			}
			if err := <-stopped; err != nil {
				t.Errorf("the first stop: %v", err)
			}
			if name == "stop" {
				requireStopped(t, s, registry, child)
				return
			}
			if got := s.Snapshot(); got.Phase != PhaseRunning || got.Generation != 2 || got.PID <= 0 {
				t.Errorf("state after %s = %+v", name, got)
			}
			if record, ok := registry.Get("tree"); !ok || record.Pid != s.Snapshot().PID {
				t.Errorf("registry after %s = %+v", name, record)
			}
		})
	}
}

// 重启与停止给旧实例的子进程同样的收尾时间：主进程先退出就立即强制终止它们，会丢失尚未写完的数据。
func TestRestartLetsChildrenFinishWithinGrace(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "finished")
	s, registry, child := startTree(t, leaderOnlyRunner{}, "outlive_parent", func(spec *config.ProcessSpec) {
		spec.Exec.Environment["GO_HELPER_DELAY"] = "1s"
		spec.Exec.Environment["GO_HELPER_MARKER_FILE"] = marker
	})
	time.Sleep(300 * time.Millisecond) // 等子进程完成信号设置
	if err := s.Restart(testCtx(t, 20*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the child was killed before it could finish: %v", err)
	}
	if model.IsPidAlive(child) {
		t.Errorf("child %d of the old instance is still running next to the new one", child)
	}
	requireSecondInstance(t, s, registry)
}

// 不肯退出的子进程最多保留 leftoverTreeGrace，之后被终止，重启照常完成；同时等待的多个重启都得到应答。
func TestRestartTerminatesStubbornChildren(t *testing.T) {
	s, registry, child := startTree(t, leaderOnlyRunner{}, "term_ignore", nil)
	time.Sleep(300 * time.Millisecond)
	ctx := testCtx(t, 30*time.Second)
	started := time.Now()
	restarted := make(chan error, 1)
	go func() { restarted <- s.Restart(ctx) }()
	waitReaping(t, s)
	if got := s.Snapshot(); got.DesiredState != DesiredUp || got.LastError != "" {
		t.Errorf("state while the old instance winds down = %+v", got)
	}
	if err := <-restarted; err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed < leftoverTreeGrace || elapsed > leftoverTreeGrace+8*time.Second {
		t.Errorf("restart took %s, want about %s", elapsed, leftoverTreeGrace)
	}
	if model.IsPidAlive(child) {
		t.Errorf("child %d of the old instance is still running next to the new one", child)
	}
	requireSecondInstance(t, s, registry)
}

func requireSecondInstance(t *testing.T, s *ProcessSupervisor, registry *PidRegistry) {
	t.Helper()
	got := s.Snapshot()
	if got.Phase != PhaseRunning || got.Generation != 2 || got.PID <= 0 {
		t.Errorf("state after restart = %+v", got)
	}
	if record, ok := registry.Get("tree"); !ok || record.Pid != got.PID || len(record.Leftovers) != 0 {
		t.Errorf("registry after restart = %+v", record)
	}
}

// 重启正在等旧实例的子进程收尾时又收到别的操作：以后到的为准，被取代的重启立即得到答复，不会再拉起实例。
func TestOperationsWhileRestartIsReaping(t *testing.T) {
	for name, tc := range map[string]struct {
		operation func(*ProcessSupervisor, context.Context) error
		restart   error // 先前的重启得到的结果
		result    error
		stopped   bool
	}{
		"stop":    {operation: (*ProcessSupervisor).Stop, restart: ErrOperationSuperseded, stopped: true},
		"restart": {operation: (*ProcessSupervisor).Restart, restart: ErrOperationSuperseded},
		"start":   {operation: (*ProcessSupervisor).Start},
		"shutdown": {
			operation: func(s *ProcessSupervisor, _ context.Context) error { s.refuseStarts(); return nil },
			restart:   errShuttingDown, stopped: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, registry, child := startTree(t, leaderOnlyRunner{}, "term_ignore", nil)
			time.Sleep(300 * time.Millisecond)
			ctx := testCtx(t, 30*time.Second)
			restarted := make(chan error, 1)
			go func() { restarted <- s.Restart(ctx) }()
			waitReaping(t, s)
			if err := tc.operation(s, ctx); err != nil {
				t.Errorf("%s = %v", name, err)
			}
			if err := <-restarted; !errors.Is(err, tc.restart) {
				t.Errorf("the superseded restart = %v, want %v", err, tc.restart)
			}
			if tc.stopped {
				requireStopped(t, s, registry, child)
				return
			}
			if model.IsPidAlive(child) {
				t.Errorf("child %d of the old instance is still running", child)
			}
			requireSecondInstance(t, s, registry)
		})
	}
}

// 停止失败后主进程才退出：没有终止流程在运行了，它的子进程仍要终止，状态随后变为 STOPPED。
func TestLateExitAfterStopFailureTerminatesChildren(t *testing.T) {
	refused := errors.New("拒绝终止")
	s, registry, child := startTree(t, leaderOnlyRunner{terminateErr: refused}, "sleep", nil)
	if err := s.Stop(testCtx(t, 10*time.Second)); !errors.Is(err, refused) {
		t.Fatalf("stop = %v", err)
	}
	if got := s.Snapshot(); got.Phase != PhaseStopFailed || got.PID <= 0 {
		t.Fatalf("state = %+v", got)
	}
	forceKillProcess(s.Snapshot().PID)
	waitSnapshot(t, s, 15*time.Second, inPhase(PhaseStopped))
	requireStopped(t, s, registry, child)
}

// 控制器关闭的预算在收尾期间用完：不再等待，直接强制终止，不留下进程与协程。
func TestCloseDuringReaping(t *testing.T) {
	s, _, child := startTree(t, leaderOnlyRunner{}, "term_ignore", nil)
	time.Sleep(300 * time.Millisecond)
	go func() { _ = s.Stop(testCtx(t, 20*time.Second)) }()
	waitReaping(t, s)
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Close(expired); err != nil {
		t.Fatal(err)
	}
	if !waitPidGone(child, time.Second) {
		t.Errorf("child %d survived close", child)
	}
}

// 删除或修改正在收尾的进程：重载等收尾结束，之后不留下旧实例的任何进程。
func TestReloadStopsWholeTree(t *testing.T) {
	for _, action := range []ReloadAction{ReloadRemoved, ReloadChanged} {
		t.Run(string(action), func(t *testing.T) {
			spec, pidFile := orphanSpec(t, "tree")
			spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_child"
			keeper := supervisorTestSpec(t, "keeper", "sleep")
			registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
			c, err := NewController([]config.ProcessSpec{spec, keeper}, registry)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Shutdown(testCtx(t, 30*time.Second)) })
			ctx := testCtx(t, 60*time.Second)
			requireAllOK(t, c.StartAll(ctx))
			old := waitReportedPid(t, pidFile)
			next := []config.ProcessSpec{keeper}
			if action == ReloadChanged {
				_ = os.Remove(pidFile)
				changed := spec.Clone()
				changed.DisplayName = "改名"
				next = append(next, changed)
			}
			results, err := c.Reload(ctx, next)
			if err != nil {
				t.Fatal(err)
			}
			for _, result := range results {
				if result.Err != nil {
					t.Errorf("%s: %v", result.Name, result.Err)
				}
			}
			if model.IsPidAlive(old) {
				t.Errorf("child %d of the old instance is still running", old)
			}
		})
	}
}

// 收尾之后仍有进程杀不掉（如权限不足）：停止必须报告失败并保留登记，再次停止时重新处理。
func TestStopReportsSurvivingLeftovers(t *testing.T) {
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	for _, desired := range []DesiredState{DesiredDown, DesiredUp} {
		t.Run(string(desired), func(t *testing.T) {
			// 事件循环退出后由测试直接调用处理函数，避免真的去找一个杀不掉的进程。
			runner := newFakeRunner()
			s := NewProcessSupervisor(fakeSpec("tree"), runner, nil, registry)
			if err := s.Close(testCtx(t, 10*time.Second)); err != nil {
				t.Fatal(err)
			}
			survivor := startTreeSurvivor(t)
			tree := &leftoverTree{leaderPID: nonexistentPID, members: []treeMember{survivor}}
			registry.RecordLeftovers("tree", tree.members)
			stopped, started := make(chan error, 1), make(chan error, 1)
			s.leftover, s.reaping, s.phase, s.desired = tree, true, PhaseStopping, desired
			s.stopWaiters = append(s.stopWaiters, stopped)
			if desired == DesiredUp {
				s.startWaiters = append(s.startWaiters, started)
			}

			s.handleLeftoversReaped(leftoversReapedEvent{tree: &leftoverTree{}}) // 过期的事件不起作用
			if !s.reaping || len(stopped) != 0 {
				t.Fatal("a stale event completed the stop")
			}
			if desired == DesiredUp {
				// 收尾期间又收到启动：新实例启动前会再清理一次残留，这里让它先行退出。
				forceKillProcess(survivor.pid)
				waitPidGone(survivor.pid, 10*time.Second)
				s.handleLeftoversReaped(leftoversReapedEvent{tree: tree})
				if err := <-stopped; err != nil {
					t.Errorf("stop = %v", err)
				}
				if err := <-started; err != nil || !runner.started("tree") {
					t.Errorf("start = %v, log %q", err, runner.log())
				}
				runner.exit("tree", 0)
				return
			}
			s.handleLeftoversReaped(leftoversReapedEvent{tree: tree})
			pid := strconv.Itoa(survivor.pid)
			if err := <-stopped; err == nil || !strings.Contains(err.Error(), pid) {
				t.Errorf("stop = %v, want it to name PID %s", err, pid)
			}
			if got := s.Snapshot(); !strings.Contains(got.LastError, pid) {
				t.Errorf("state = %+v", got)
			}
			if record, ok := registry.Get("tree"); !ok || len(record.Leftovers) != 1 {
				t.Errorf("record = %+v, %v", record, ok)
			}
			s.rootCtx, s.loopDone = context.Background(), make(chan struct{})
			s.handleStop(stopRequest{reply: stopped})
			s.handleLeftoversReaped((<-s.mailbox).(leftoversReapedEvent))
			if err := <-stopped; err != nil || model.IsPidAlive(survivor.pid) {
				t.Errorf("second stop = %v, survivor alive = %v", err, model.IsPidAlive(survivor.pid))
			}
			if _, ok := registry.Get("tree"); ok {
				t.Error("the record outlived the process")
			}
		})
	}
}

// startTreeSurvivor 启动一个长驻的辅助进程，充当残留进程。
func startTreeSurvivor(t *testing.T) treeMember {
	t.Helper()
	spec := supervisorTestSpec(t, "survivor", "sleep")
	handle, err := NewOSProcessRunner().Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	go handle.Wait()
	t.Cleanup(func() { forceKillProcess(handle.PID); <-handle.Done() })
	return newTreeMember(handle.PID)
}
