//go:build !windows

package process

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// startSignalHelper 启动会自行处理 SIGTERM 的辅助进程，并等待其信号处理器安装完成。
func startSignalHelper(t *testing.T, name, action string, shutdownTimeout time.Duration, env map[string]string) (*OSProcessRunner, *ProcessHandle, func(context.Context) error) {
	t.Helper()
	readyFile := filepath.Join(t.TempDir(), "ready")
	spec := supervisorTestSpec(t, name, action)
	spec.Exec.Environment["GO_HELPER_READY_FILE"] = readyFile
	for key, value := range env {
		spec.Exec.Environment[key] = value
	}
	spec.Shutdown.Timeout = shutdownTimeout
	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forceKillProcess(handle.PID) })
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("helper process did not install its signal handler in time")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return runner, handle, func(ctx context.Context) error { return runner.Terminate(ctx, spec, handle) }
}

// 未配置 shutdown.command 时，SIGTERM 之后必须按 shutdown.timeout 等待进程自行退出。
// 辅助进程收到 SIGTERM 后需要 2.5 秒完成收尾：旧实现固定 2 秒即 SIGKILL，会得到非零退出码。
func TestTerminateWaitsShutdownTimeoutAfterSIGTERM(t *testing.T) {
	_, handle, terminate := startSignalHelper(t, "graceful-term", "term_delay", 15*time.Second,
		map[string]string{"GO_HELPER_DELAY": "2500ms"})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	elapsed := time.Since(start)
	exit := handle.Wait()
	if exit.Code != 0 {
		t.Fatalf("process was killed before finishing its graceful shutdown: exit=%+v elapsed=%s", exit, elapsed)
	}
	if elapsed < 2*time.Second || elapsed > 10*time.Second {
		t.Fatalf("Terminate returned after %s, want roughly the 2.5s the process needs", elapsed)
	}
}

// 优雅窗口用尽后仍未退出的进程必须被强制终止，且等待时长以 shutdown.timeout 为准。
func TestTerminateForceKillsAfterShutdownTimeout(t *testing.T) {
	_, handle, terminate := startSignalHelper(t, "ignore-term", "term_ignore", 300*time.Millisecond, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := terminate(ctx); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	elapsed := time.Since(start)
	if exit := handle.Wait(); exit.Code == 0 {
		t.Fatalf("process ignoring SIGTERM exited cleanly, want forced kill: %+v", exit)
	}
	if elapsed < 250*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("Terminate returned after %s, want shortly after the 300ms shutdown timeout", elapsed)
	}
}
