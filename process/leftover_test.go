package process

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

// readChildPid 读取辅助进程写出的子进程 PID。
func readChildPid(t *testing.T, pidFile string) int {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child PID was not reported: %v", err)
	}
	pid, err := strconv.Atoi(string(data))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid child PID %q", data)
	}
	return pid
}

// killReportedChildOnCleanup 测试结束时终止 pidFile 中记录的子进程，并等它退出后再清理临时目录。
func killReportedChildOnCleanup(t *testing.T, pidFile string) {
	t.Helper()
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, _ := strconv.Atoi(string(data))
		if pid <= 0 {
			return
		}
		forceKillProcess(pid)
		waitPidGone(pid, 5*time.Second)
	})
}

func waitPidGone(pid int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if !model.IsPidAlive(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return !model.IsPidAlive(pid)
}

// orphanSpec 返回一个“启动子进程后自己退出”的进程配置，以及子进程 PID 的上报文件。
func orphanSpec(t *testing.T, name string) (config.ProcessSpec, string) {
	t.Helper()
	spec := supervisorTestSpec(t, name, "spawn_orphan_exit")
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	spec.Exec.Environment["GO_HELPER_CHILD_PID_FILE"] = pidFile
	killReportedChildOnCleanup(t, pidFile)
	return spec, pidFile
}

// 主进程崩溃后它启动的子进程不会跟着退出。重启前必须先终止它们，
// 否则旧的子进程仍占着端口和文件，新实例会反复启动失败。
func TestSupervisorTerminatesLeftoverChildrenBeforeRestart(t *testing.T) {
	spec, pidFile := orphanSpec(t, "crash-leaves-children")
	// 第一次运行留下子进程后以退出码 1 结束；重启后的实例正常长驻。
	spec.Exec.Environment["GO_HELPER_MARKER_FILE"] = filepath.Join(t.TempDir(), "crashed-once")

	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	s := NewProcessSupervisor(spec, nil, nil, registry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	restarted := waitSnapshot(t, s, 15*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Generation >= 2 && snapshot.Phase == PhaseRunning
	})
	orphan := readChildPid(t, pidFile)
	if !waitPidGone(orphan, 3*time.Second) {
		t.Fatalf("child %d of the crashed instance is still running next to the new instance: %+v", orphan, restarted)
	}
	// 登记随之换成新实例：控制器此时崩溃，下次启动要清理的是它，而不是早已终止的旧子进程。
	if record, ok := registry.Get(spec.Name); !ok || record.Pid != restarted.PID || len(record.Leftovers) != 0 {
		t.Errorf("registry after the restart = %+v (found=%v), want PID %d", record, ok, restarted.PID)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 主进程正常退出且不会重启时（启动脚本拉起服务后自己结束），它留下的进程不能被动：
// 只有在再次启动该进程之前才终止它们。
func TestSupervisorKeepsChildrenOfNormallyExitedLeaderUntilNextStart(t *testing.T) {
	spec, pidFile := orphanSpec(t, "wrapper-exits-cleanly")
	spec.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"

	s := NewProcessSupervisor(spec, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 10*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Generation == 1 && snapshot.Phase == PhaseStopped && snapshot.DesiredState == DesiredDown
	})
	first := readChildPid(t, pidFile)
	time.Sleep(300 * time.Millisecond)
	if !model.IsPidAlive(first) {
		t.Fatal("child of a normally exited leader was terminated although the process was not restarted")
	}

	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 10*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Generation == 2 && snapshot.Phase == PhaseStopped
	})
	if !waitPidGone(first, 3*time.Second) {
		t.Fatalf("child %d of the previous instance survived the next start", first)
	}
	if second := readChildPid(t, pidFile); second == first || !model.IsPidAlive(second) {
		t.Fatalf("the new instance's own child (%d) must not be affected", second)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 主进程崩溃后不再重启（策略 never / 重试耗尽）时残留进程保持原样，但要登记到 PID 注册表：
// 控制器异常退出（来不及执行停止流程）后，下一个控制器的启动清理据此终止它们，而不是让新实例与它们并存。
func TestLeftoversAreRecordedForNextControllerCleanup(t *testing.T) {
	spec, pidFile := orphanSpec(t, "crashed-for-good")
	spec.Restart.Policy = config.RestartNever
	registryPath := filepath.Join(t.TempDir(), "pids.json")

	s := NewProcessSupervisor(spec, nil, nil, NewPidRegistry(registryPath))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 10*time.Second, func(snapshot ProcessSnapshot) bool { return snapshot.Phase == PhaseFailed })
	orphan := readChildPid(t, pidFile)
	if !model.IsPidAlive(orphan) {
		t.Fatal("leftover child must stay untouched while the process is not being restarted")
	}
	// 这里不关闭 supervisor：正常关闭会把残留进程一并停掉，要验证的是控制器来不及关闭的情形。
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer closeCancel()
		_ = s.Close(closeCtx)
	})

	// Windows 上残留成员里还可能有随主进程创建的控制台宿主（conhost.exe），因此只要求包含该子进程。
	record, ok := NewPidRegistry(registryPath).Get(spec.Name)
	recorded := false
	for _, leftover := range record.Leftovers {
		if leftover.Pid == orphan && leftover.CreateTime > 0 {
			recorded = true
		}
	}
	if !ok || record.Pid != 0 || !recorded {
		t.Fatalf("leftover child %d was not recorded for the next controller: %+v (found=%v)", orphan, record, ok)
	}

	registry := NewPidRegistry(registryPath)
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
	if !waitPidGone(orphan, 5*time.Second) {
		t.Fatalf("startup cleanup left the recorded leftover %d running", orphan)
	}
	if _, ok := registry.Get(spec.Name); ok {
		t.Fatal("registry record should be removed once the leftovers are gone")
	}
}

// 登记的残留进程同样按“PID + 创建时间”确认身份，PID 被无关进程复用时不能误杀。
func TestCleanupSparesRecordedLeftoverWhenCreateTimeDiffers(t *testing.T) {
	spec, handle := startLeftover(t, "leftover-pid-reused")
	actual := processCreateTime(handle.PID)
	if actual <= 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}
	registry := writeRegistryFile(t, PidRecord{
		Name:      spec.Name,
		Leftovers: []ProcessIdentity{{Pid: handle.PID, CreateTime: actual - 60_000}},
	})
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
	if waitLeftoverExit(handle, 500*time.Millisecond) {
		t.Fatal("process with a different create time was killed as a recorded leftover")
	}
	if _, ok := registry.Get(spec.Name); ok {
		t.Fatal("stale leftover record should be dropped")
	}
}

// 不知道主进程的创建时间就无法确认哪些进程是它留下的，此时不做采集。
func TestCollectLeftoverMembersRequiresLeaderIdentity(t *testing.T) {
	if members := collectLeftoverMembers(os.Getpid(), 0); len(members) != 0 {
		t.Fatalf("collected leftovers without knowing the leader's identity: %+v", members)
	}
}

// exitedWrapper 启动一个"拉起子进程后以退出码 0 结束"的进程，等主进程退出后返回仍在运行的子进程 PID。
func exitedWrapper(t *testing.T, ctx context.Context, s *ProcessSupervisor, pidFile string) int {
	t.Helper()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitSnapshot(t, s, 10*time.Second, func(snapshot ProcessSnapshot) bool {
		return snapshot.Generation == 1 && snapshot.Phase == PhaseStopped && snapshot.PID <= 0
	})
	child := readChildPid(t, pidFile)
	if !model.IsPidAlive(child) {
		t.Fatal("test setup: the wrapper's child should still be running")
	}
	return child
}

// 主进程早已自行退出、只剩它拉起的进程在运行时，停止该进程必须把它们一并停掉：
// 否则 stop 之后服务仍占着端口和文件，状态却显示已停止。
func TestSupervisorStopTerminatesLeftoversOfExitedLeader(t *testing.T) {
	spec, pidFile := orphanSpec(t, "wrapper-then-stop")
	spec.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	s := NewProcessSupervisor(spec, nil, nil, registry)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	child := exitedWrapper(t, ctx, s, pidFile)
	if _, ok := registry.Get(spec.Name); !ok {
		t.Fatal("test setup: the leftover child should be recorded in the registry")
	}

	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if model.IsPidAlive(child) {
		t.Fatalf("stop returned although the leftover child %d is still running", child)
	}
	if snapshot := s.Snapshot(); snapshot.Phase != PhaseStopped || snapshot.LastError != "" {
		t.Fatalf("unexpected state after stop: %+v", snapshot)
	}
	if record, ok := registry.Get(spec.Name); ok {
		t.Fatalf("registry record should be removed once the leftovers are gone: %+v", record)
	}
	// 再停一次是空操作，不报错。
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 残留的往往就是真实服务：停止时与停止运行中的实例一样先执行 shutdown.command，
// 给它优雅退出的机会；它们退出后立即返回，不必等满 shutdown.timeout。
func TestSupervisorStopUsesShutdownCommandForLeftovers(t *testing.T) {
	spec, pidFile := orphanSpec(t, "wrapper-graceful-stop")
	spec.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"
	marker := filepath.Join(t.TempDir(), "shutdown-command-ran")
	spec.Shutdown.Command = helperExe(t)
	spec.Shutdown.Args = []string{"-test.run=TestHelperProcess", "--", "stop-reported-child", pidFile, marker}
	spec.Shutdown.Timeout = 20 * time.Second
	s := NewProcessSupervisor(spec, nil, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	child := exitedWrapper(t, ctx, s, pidFile)

	started := time.Now()
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("shutdown.command was not executed for the leftover processes: %v", err)
	}
	if model.IsPidAlive(child) {
		t.Fatalf("leftover child %d is still running after stop", child)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("stop took %s although the leftovers exited right after shutdown.command", elapsed)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// 关闭控制器（以及 stop-all）就是停止全部进程，主进程自行退出后留下的进程也在其中。
func TestControllerShutdownTerminatesLeftovers(t *testing.T) {
	for _, operation := range []string{"shutdown", "stop-all"} {
		t.Run(operation, func(t *testing.T) {
			wrapper, pidFile := orphanSpec(t, "wrapper")
			wrapper.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"
			keeper := supervisorTestSpec(t, "keeper", "sleep")
			registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
			controller, err := NewController([]config.ProcessSpec{wrapper, keeper}, registry)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			t.Cleanup(func() {
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer shutdownCancel()
				controller.Shutdown(shutdownCtx)
			})
			controller.StartAll(ctx)
			waitSnapshot(t, controller.supervisors["wrapper"], 10*time.Second, func(snapshot ProcessSnapshot) bool {
				return snapshot.Generation == 1 && snapshot.Phase == PhaseStopped && snapshot.PID <= 0
			})
			child := readChildPid(t, pidFile)
			if !model.IsPidAlive(child) {
				t.Fatal("test setup: the wrapper's child should still be running")
			}

			var results []ProcessOperationResult
			if operation == "shutdown" {
				results = controller.Shutdown(ctx)
			} else {
				results = controller.StopAll(ctx)
			}
			for _, result := range results {
				if result.Err != nil {
					t.Fatalf("%s %s: %v", operation, result.Name, result.Err)
				}
			}
			if model.IsPidAlive(child) {
				t.Fatalf("%s returned although the leftover child %d is still running", operation, child)
			}
			if records := registry.All(); len(records) != 0 {
				t.Fatalf("registry should be empty after %s: %+v", operation, records)
			}
		})
	}
}

// 主进程退出时登记到的可能只是启动器，它随后才拉起真正的服务再退出。停止时必须找到这个服务，
// 而不是看到登记的成员都已退出就报告成功。
func TestStopFindsServiceLaunchedAfterRecording(t *testing.T) {
	spec, pidFile := orphanSpec(t, "launcher")
	spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_launcher_exit"
	spec.Exec.Environment["GO_HELPER_DELAY"] = "700ms"
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	s := NewProcessSupervisor(spec, nil, nil, registry)
	t.Cleanup(func() { _ = s.Close(testCtx(t, 20*time.Second)) })
	requireNoError(t, s.Start(testCtx(t, 20*time.Second)))
	waitSnapshot(t, s, 10*time.Second, inPhase(PhaseStopped))
	record, ok := registry.Get(spec.Name)
	if !ok || len(record.Leftovers) == 0 {
		t.Fatalf("test setup: the launcher should be recorded: %+v, %v", record, ok)
	}
	service := waitReportedPid(t, pidFile)
	for _, launcher := range record.Leftovers {
		if launcher.Pid == service {
			t.Skip("机器过慢：登记时服务已经启动")
		}
	}
	time.Sleep(200 * time.Millisecond) // 等启动器退出
	requireNoError(t, s.Stop(testCtx(t, 20*time.Second)))
	if model.IsPidAlive(service) {
		t.Errorf("service %d is still running after stop", service)
	}
	if record, ok := registry.Get(spec.Name); ok {
		t.Errorf("registry after stop = %+v", record)
	}
}

// 残留进程按 shutdown.timeout 优雅停止，可能长达数分钟；关闭预算用完时必须能立即改为强制终止，
// 不能让控制器在它们还在运行时就退出。
func TestCloseInterruptsGracefulStopOfLeftovers(t *testing.T) {
	spec, pidFile := orphanSpec(t, "slow-leftover")
	spec.Exec.Environment["GO_HELPER_EXIT_CODE"] = "0"
	// 关闭命令什么也不做就结束，随后按 shutdown.timeout 等残留进程自行退出。
	spec.Shutdown = config.ShutdownSpec{Command: helperExe(t), Args: []string{"-test.run=^$"}, Timeout: 5 * time.Minute}
	s := NewProcessSupervisor(spec, nil, nil, nil)
	child := exitedWrapper(t, testCtx(t, 20*time.Second), s, pidFile)
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(testCtx(t, time.Minute)) }()
	waitSnapshot(t, s, 10*time.Second, inPhase(PhaseStopping))
	started := time.Now()
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	requireNoError(t, s.Close(expired))
	if !waitPidGone(child, 2*time.Second) {
		t.Errorf("leftover %d survived close", child)
	}
	if elapsed := time.Since(started); elapsed > 20*time.Second {
		t.Errorf("close took %s", elapsed)
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Error("the pending stop never returned")
	}
}

// 关闭命令常是脚本，由它调用的客户端发出请求。命令超时后要连同它启动的进程一起终止。
func TestTimedOutShutdownCommandIsTerminatedAsTree(t *testing.T) {
	spec, pidFile := orphanSpec(t, "slow-command")
	spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_child" // 关闭命令与受管进程使用相同的环境变量
	spec.Shutdown.Command, spec.Shutdown.Args = helperExe(t), []string{"-test.run=TestHelperProcess"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan bool, 1)
	go func() { finished <- runShutdownCommand(ctx, spec, nil) }()
	child := waitReportedPid(t, pidFile)
	cancel()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("runShutdownCommand did not return")
	}
	if !waitPidGone(child, 5*time.Second) {
		t.Errorf("client %d started by the shutdown command is still running", child)
	}
}
