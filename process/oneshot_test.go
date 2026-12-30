package process

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

// 一次性任务（建库、迁移）作依赖时，可能在编排查询它的状态之前就已正常结束，不能因此不启动下游。
func TestOneShotDependencyDoesNotBlockDependents(t *testing.T) {
	t.Run("finishes immediately", func(t *testing.T) {
		for range 200 {
			runner := newFakeRunner()
			runner.onStart = func(name string, _ uint64) (int, bool) { return 0, name == "migrate" }
			c := fakeController(t, runner, nil, fakeSpec("migrate"), fakeSpec("app", "migrate"))
			requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
			if !runner.started("app") {
				t.Fatal("app was not started")
			}
		}
	})
	// 首次没能启动（如文件暂时被占用），退避后重试成功并很快结束。
	t.Run("finishes after a retry", func(t *testing.T) {
		runner := newFakeRunner()
		runner.startErr = func(name string, generation uint64) error {
			if name == "migrate" && generation == 1 {
				return errFakeStart
			}
			return nil
		}
		runner.onStart = func(name string, _ uint64) (int, bool) { return 0, name == "migrate" }
		c := fakeController(t, runner, nil, fakeSpec("migrate"), fakeSpec("app", "migrate"))
		requireAllOK(t, c.StartAll(testCtx(t, waitLimit)))
		if !runner.started("app") {
			t.Fatal("app was not started")
		}
	})
	// 等待重试期间被用户停止的不算完成，即使它以前成功运行过。
	t.Run("stopped while waiting for a retry", func(t *testing.T) {
		runner := newFakeRunner()
		runner.startErr = func(name string, generation uint64) error {
			if name == "migrate" && generation > 1 {
				return errFakeStart
			}
			return nil
		}
		runner.onStart = func(name string, _ uint64) (int, bool) { return 0, name == "migrate" }
		migrate := fakeSpec("migrate")
		migrate.Restart.InitialDelay, migrate.Restart.MaxDelay = time.Hour, time.Hour
		c := fakeController(t, runner, nil, migrate, fakeSpec("app", "migrate"))
		ctx := testCtx(t, waitLimit)
		if err := c.StartProcess(ctx, "migrate"); err != nil {
			t.Fatal(err)
		}
		waitSnapshot(t, c.supervisors["migrate"], waitLimit, inPhase(PhaseStopped))
		done := make(chan []ProcessOperationResult, 1)
		go func() { done <- c.StartAll(ctx) }()
		waitSnapshot(t, c.supervisors["migrate"], waitLimit, inPhase(PhaseBackoff))
		if err := c.supervisors["migrate"].Stop(ctx); err != nil {
			t.Fatal(err)
		}
		<-done
		if runner.started("app") {
			t.Error("app was started although its dependency never ran")
		}
	})
}

// 对运行中的进程执行 start 会清零重试计数；查询结果必须同步更新，而不是等到下一次状态变化。
func TestStartOnRunningProcessPublishesResetRestartCount(t *testing.T) {
	runner := newFakeRunner()
	s := fakeSupervisor(t, fakeSpec("app"), runner, nil)
	ctx := testCtx(t, waitLimit)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	runner.exit("app", 1)
	if got := waitSnapshot(t, s, waitLimit, runningGeneration(2)); got.RestartCount != 1 {
		t.Fatalf("restartCount = %d, want 1", got.RestartCount)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot(); got.RestartCount != 0 || got.Generation != 2 {
		t.Errorf("snapshot after start = %+v", got)
	}
}

// 已失败的依赖在重载时随依赖它的进程一并被拉起，结果必须如实报告。
func TestReloadReportsRevivedDependency(t *testing.T) {
	runner := newFakeRunner()
	broken := true
	runner.startErr = func(name string, _ uint64) error {
		if name == "db" && broken {
			return errFakeStart
		}
		return nil
	}
	db, app := fakeSpec("db"), fakeSpec("app", "db")
	db.Restart.Policy = config.RestartNever
	c := fakeController(t, runner, nil, db, app, fakeSpec("other"))
	ctx := testCtx(t, waitLimit)
	c.StartAll(ctx)
	if got := mustSnapshot(t, c, "db"); got.Phase != PhaseFailed {
		t.Fatalf("db = %+v", got)
	}
	broken = false
	app.DisplayName = "改名"
	results, err := c.Reload(ctx, []config.ProcessSpec{db, app, fakeSpec("other")})
	if err != nil {
		t.Fatal(err)
	}
	byName := reloadByName(t, results)
	if got := byName["db"]; got.Action != ReloadUnchanged || !got.Started || got.Err != nil {
		t.Errorf("db = %+v, want an unchanged process reported as started", got)
	}
	if got := byName["other"]; got.Started {
		t.Errorf("other was already running: %+v", got)
	}
}

// 实例已经退出时不再等待关闭命令，但它确实运行过：不能当作"没有送达"而立即强制终止。
func TestCancelledShutdownCommandCountsAsDelivered(t *testing.T) {
	spec, _ := ioSpec(t, "listen")
	spec.Shutdown.Command, spec.Shutdown.Args = spec.Exec.Command, spec.Exec.Args
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	started := time.Now()
	if !runShutdownCommand(ctx, spec, nil) {
		t.Error("cancelled command reported as not delivered")
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("returned %s after cancellation", elapsed)
	}
}

// 无法读取注册表不影响启动，也不能把原文件当作空表覆盖之前静默忽略。
func TestRegistryReportsUnreadableFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	if err := os.Mkdir(path, 0o755); err != nil { // 目录：存在但读不出内容
		t.Fatal(err)
	}
	output := captureLogs(t, func() {
		if records := NewPidRegistry(path).All(); len(records) != 0 {
			t.Errorf("records = %+v", records)
		}
		NewPidRegistry(filepath.Join(t.TempDir(), "missing.json"))
	})
	if strings.Count(output, "无法读取 PID 注册表") != 1 {
		t.Errorf("log = %q", output)
	}
}

// captureLogs 返回 fn 执行期间输出的日志。
func captureLogs(t *testing.T, fn func()) string {
	t.Helper()
	previous := slog.Default()
	defer slog.SetDefault(previous)
	var buffer bytes.Buffer // TextHandler 内部已串行化写入
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, nil)))
	fn()
	return buffer.String()
}
