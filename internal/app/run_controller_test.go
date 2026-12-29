package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"procctl/internal/localrpc"
	"procctl/process"
)

func callRPC(t *testing.T, dir string, request localrpc.Request) (localrpc.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return localrpc.Call(ctx, dir, request)
}

func waitRPCState(t *testing.T, dir, state string) *localrpc.StatusPayload {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if response, err := callRPC(t, dir, localrpc.Request{Method: "status"}); err == nil && response.Status != nil && response.Status.State == state {
			return response.Status
		}
	}
	t.Fatalf("controller did not reach %s", state)
	return nil
}

func waitExitCode(t *testing.T, exit <-chan int) int {
	t.Helper()
	select {
	case code := <-exit:
		return code
	case <-time.After(30 * time.Second):
		t.Fatal("controller did not exit")
		return -1
	}
}

func requireUnlocked(t *testing.T, dir string) {
	t.Helper()
	lock := flock.New(filepath.Join(dir, LockFileName))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		t.Fatalf("instance lock is still held: %v %v", locked, err)
	}
	_ = lock.Unlock()
}

// 守护模式的完整生命周期：编排 → RPC 可用 → 单进程启停 → 重载 → 关闭，
// 退出码为 0，受管进程全部停止，状态文件落到 STOPPED，实例锁释放。
func TestDaemonLifecycle(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	writeReloadConfig(t, configPath, reloadTestProcess{name: "db", revision: "1"}, reloadTestProcess{name: "web", revision: "1", dependencies: []string{"db"}})
	exit := make(chan int, 1)
	go func() { exit <- RunController(configPath, true, dir) }()

	status := waitRPCState(t, dir, "RUNNING")
	if status.ControllerPID != os.Getpid() || status.SchemaVersion != 2 || !filepath.IsAbs(status.ConfigFile) || len(status.Processes) != 2 {
		t.Fatalf("status = %+v", status)
	}
	pids := map[string]int{}
	for _, snapshot := range status.Processes {
		if !snapshot.Ready() {
			t.Fatalf("not ready: %+v", snapshot)
		}
		pids[snapshot.Name] = snapshot.PID
	}
	// 同一数据目录下第二个控制器必须被实例锁拒绝，且不影响正在运行的这个。
	if code := RunController(configPath, true, dir); code != 1 {
		t.Errorf("second controller exit code = %d, want 1", code)
	}
	for _, step := range []struct {
		request localrpc.Request
		ok      bool
	}{
		{localrpc.Request{Method: "ping"}, true},
		{localrpc.Request{Method: "stop", Name: "web"}, true},
		{localrpc.Request{Method: "start", Name: "web"}, true},
		{localrpc.Request{Method: "restart", Name: "web"}, true},
		{localrpc.Request{Method: "start", Name: "ghost"}, false},
		{localrpc.Request{Method: "reload"}, true},
		{localrpc.Request{Method: "bogus"}, false},
	} {
		response, err := callRPC(t, dir, step.request)
		if err != nil || response.OK != step.ok || (response.Error == "") != step.ok {
			t.Errorf("%+v: response = %+v, %v", step.request, response, err)
		}
	}
	if after := waitRPCState(t, dir, "RUNNING"); after.Processes[0].PID != pids["db"] || after.Processes[1].PID == pids["web"] {
		t.Errorf("db must keep running and web must be a new instance: before %v, after %+v", pids, after.Processes)
	} else {
		pids["web"] = after.Processes[1].PID
	}

	if response, err := callRPC(t, dir, localrpc.Request{Method: "shutdown"}); err != nil || !response.OK {
		t.Fatalf("shutdown = %+v, %v", response, err)
	}
	if code := waitExitCode(t, exit); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	for name, pid := range pids {
		if !waitProcessGone(pid) {
			t.Errorf("%s (PID %d) survived the controller", name, pid)
		}
	}
	final := ReadControllerStatus(dir)
	if final == nil || final.State != "STOPPED" || len(final.Processes) != 2 || final.Processes[0].Status != process.PhaseStopped {
		t.Errorf("final status = %+v", final)
	}
	if records := process.NewPidRegistry(filepath.Join(dir, PidRegistryFileName)).All(); len(records) != 0 {
		t.Errorf("PID registry still has %+v", records)
	}
	if _, err := callRPC(t, dir, localrpc.Request{Method: "ping"}); err == nil {
		t.Error("RPC endpoint survived the controller")
	}
	requireUnlocked(t, dir)
}

// 交互模式：命令从标准输入读取，exit 后优雅关闭；不开放 RPC 端点。
func TestInteractiveLifecycle(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	writeReloadConfig(t, configPath, reloadTestProcess{name: "web", revision: "1"})
	inReader, inWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outReader, outWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inReader, outWriter
	restored := false
	restore := func() {
		if !restored {
			restored = true
			os.Stdin, os.Stdout = stdin, stdout
			_ = outWriter.Close()
			_ = inWriter.Close()
		}
	}
	defer restore()
	output := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(outReader)
		output <- string(data)
	}()
	if _, err := io.WriteString(inWriter, "status\nreload\nexit\n"); err != nil {
		t.Fatal(err)
	}
	exit := make(chan int, 1)
	go func() { exit <- RunController(configPath, false, dir) }()
	code := waitExitCode(t, exit)
	restore()
	text := <-output
	if code != 0 || !strings.Contains(text, "web") || !strings.Contains(text, "RUNNING") {
		t.Fatalf("exit code %d, output:\n%s", code, text)
	}
	if final := ReadControllerStatus(dir); final == nil || final.State != "STOPPED" || final.Processes[0].PID > 0 {
		t.Errorf("final status = %+v", final)
	}
	requireUnlocked(t, dir)
}

func TestRunControllerFailures(t *testing.T) {
	configDir := t.TempDir()
	valid := filepath.Join(configDir, "valid.yml")
	writeReloadConfig(t, valid, reloadTestProcess{name: "web", revision: "1"})
	broken := filepath.Join(configDir, "broken.yml")
	if err := os.WriteFile(broken, []byte("version: 2\nprocesses: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func(dir string) int{
		"broken config":  func(dir string) int { return RunController(broken, true, dir) },
		"missing config": func(dir string) int { return RunController(filepath.Join(configDir, "missing.yml"), false, dir) },
		"missing data directory": func(dir string) int {
			return RunController(valid, true, filepath.Join(dir, "missing", "deeper"))
		},
		"lock held": func(dir string) int {
			lock := flock.New(filepath.Join(dir, LockFileName))
			if locked, err := lock.TryLock(); err != nil || !locked {
				t.Fatalf("lock: %v %v", locked, err)
			}
			defer lock.Unlock()
			return RunController(valid, true, dir)
		},
	} {
		dir := t.TempDir()
		if code := run(dir); code != 1 {
			t.Errorf("%s: exit code = %d, want 1", name, code)
		}
		if st := ReadControllerStatus(dir); st != nil {
			t.Errorf("%s: status file was written: %+v", name, st)
		}
		requireUnlocked(t, dir)
	}
}

// 控制器启动时清理上次崩溃遗留的实例，之后启动自己的新实例。
func TestStartupTerminatesLeftoverInstance(t *testing.T) {
	first, pid := newRunningTestRuntime(t, "web")
	_ = first
	dir := t.TempDir()
	registry := process.NewPidRegistry(filepath.Join(dir, PidRegistryFileName))
	registry.Record("web", pid)
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	writeReloadConfig(t, configPath, reloadTestProcess{name: "web", revision: "1"})
	rt, err := NewControllerRuntime(configPath, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.DoShutdown()
	rt.StartProcesses()
	rt.StartProcesses()
	if !waitProcessGone(pid) {
		t.Fatal("leftover instance survived startup")
	}
	if got := runningPids(t, rt)["web"]; got == pid {
		t.Fatal("the leftover was adopted instead of replaced")
	}
}

// 清理遗留进程可能要等到它们的 shutdown.timeout 用尽。期间 RPC 必须可用：能看到控制器正在启动，也能让它停下来；
// 但在清理结束之前不能启动任何进程，否则新实例会与遗留实例同时运行。
func TestRPCIsAvailableDuringLeftoverCleanup(t *testing.T) {
	newRuntime := func(t *testing.T) (*ControllerRuntime, string, chan struct{}, chan struct{}) {
		dir := t.TempDir()
		configPath := filepath.Join(t.TempDir(), "processes.yml")
		writeReloadConfig(t, configPath, reloadTestProcess{name: "web", revision: "1"})
		rt, err := NewControllerRuntime(configPath, dir)
		if err != nil {
			t.Fatal(err)
		}
		cleaning, finish := make(chan struct{}), make(chan struct{})
		rt.cleanLeftovers = func() { close(cleaning); <-finish }
		t.Cleanup(rt.DoShutdown)
		if err := rt.StartRPC(dir); err != nil {
			t.Fatal(err)
		}
		return rt, dir, cleaning, finish
	}
	t.Run("start waits", func(t *testing.T) {
		rt, dir, cleaning, finish := newRuntime(t)
		// 在编排开始之前到达的请求同样要等清理结束。
		started := make(chan localrpc.Response, 1)
		go func() {
			response, _ := callRPC(t, dir, localrpc.Request{Method: "start", Name: "web"})
			started <- response
		}()
		time.Sleep(100 * time.Millisecond)
		go rt.StartProcesses()
		<-cleaning
		status := waitRPCState(t, dir, "STARTING")
		if len(started) != 0 || status.Processes[0].Generation != 0 {
			t.Errorf("a process was started before the cleanup finished: %+v", status.Processes)
		}
		close(finish)
		if response := <-started; !response.OK {
			t.Errorf("start = %+v", response)
		}
		if status := waitRPCState(t, dir, "RUNNING"); status.Processes[0].Generation != 1 {
			t.Errorf("status = %+v", status.Processes)
		}
	})
	t.Run("shutdown", func(t *testing.T) {
		rt, dir, cleaning, finish := newRuntime(t)
		go rt.StartProcesses()
		<-cleaning
		if response, err := callRPC(t, dir, localrpc.Request{Method: "shutdown"}); err != nil || !response.OK {
			t.Fatalf("shutdown = %+v, %v", response, err)
		}
		close(finish)
		<-rt.startDone
		rt.DoShutdown()
		if snapshot := rt.controller.Snapshots()[0]; snapshot.Generation != 0 {
			t.Errorf("a process was started after the shutdown request: %+v", snapshot)
		}
	})
	t.Run("never started", func(t *testing.T) {
		rt, _, cleaning, _ := newRuntime(t)
		done := make(chan struct{})
		go func() { defer close(done); rt.DoShutdown() }()
		select {
		case <-done:
		case <-cleaning:
			t.Error("a controller that is shutting down must not start cleaning")
		case <-time.After(20 * time.Second):
			t.Fatal("shutdown is blocked")
		}
	})
}

func contextWithTimeout(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), timeout)
}

// 守护模式下本机 RPC 起不来（端点被占用）时控制器无法被外部命令管理：不启动任何受管进程，以非零退出码结束，
// 释放实例锁，并把状态文件落到 STOPPED。
func TestDaemonExitsWhenRPCEndpointIsOccupied(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	writeReloadConfig(t, configPath, reloadTestProcess{name: "web", revision: "1"})
	// 另一个程序占着这个数据目录的 RPC 端点（但没有持有实例锁）。
	occupant, err := localrpc.StartServer(dir, func(context.Context, localrpc.Request) localrpc.Response {
		return localrpc.Response{OK: true, Error: "occupant"}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = occupant.Close(ctx)
	}()
	var logged bytes.Buffer
	previous := slog.Default()
	defer slog.SetDefault(previous)

	exit := make(chan int, 1)
	go func() {
		slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
		exit <- RunController(configPath, true, dir)
	}()
	if code := waitExitCode(t, exit); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	requireUnlocked(t, dir)
	final := ReadControllerStatus(dir)
	if final == nil || final.State != "STOPPED" {
		t.Fatalf("final status = %+v", final)
	}
	for _, snapshot := range final.Processes {
		if snapshot.PID > 0 || snapshot.Generation != 0 {
			t.Errorf("a managed process was started although RPC is unavailable: %+v", snapshot)
		}
	}
	if !strings.Contains(logged.String(), "启动本机 RPC 服务失败") {
		t.Errorf("the reason was not logged:\n%s", logged.String())
	}
	// 占用者不受影响。
	if response, err := callRPC(t, dir, localrpc.Request{Method: "ping"}); err != nil || response.Error != "occupant" {
		t.Errorf("occupant = %+v, %v", response, err)
	}
}
