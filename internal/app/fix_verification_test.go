package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

// TestStatusWriterWriteFinalIsLast 验证 WriteFinal 先停止周期写入再写 STOPPED，
// 后续周期写入不会覆盖最终状态。
func TestStatusWriterWriteFinalIsLast(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.ProcessConfig{Name: "sw-final", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := process.NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	path := filepath.Join(dir, StatusFileName)
	sw := NewStatusWriter(pm, path, "test.yml")
	sw.Start()

	sw.SetState("RUNNING")
	time.Sleep(100 * time.Millisecond)

	sw.WriteFinal()

	// 等待足够长时间，确认周期写入不会覆盖 STOPPED
	time.Sleep(2 * statusInterval)

	st := ReadControllerStatus(dir)
	if st == nil {
		t.Fatal("状态文件应可读取")
	}
	if st.State != "STOPPED" {
		t.Fatalf("WriteFinal 后状态 = %s, want STOPPED（周期写入可能覆盖了最终状态）", st.State)
	}
}

// TestStatusWriterStopIdempotent 验证 Stop 和 WriteFinal 可多次安全调用。
func TestStatusWriterStopIdempotent(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.ProcessConfig{Name: "sw-idem", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := process.NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	path := filepath.Join(dir, StatusFileName)
	sw := NewStatusWriter(pm, path, "test.yml")
	sw.Start()

	sw.Stop()
	sw.Stop() // 第二次调用不 panic
	sw.WriteFinal()
	sw.WriteFinal() // 幂等

	st := ReadControllerStatus(dir)
	if st == nil || st.State != "STOPPED" {
		t.Fatalf("多次 Stop/WriteFinal 后状态异常: %+v", st)
	}
}

// TestReportStatusLoopStopsOnSignal 验证 reportStatusLoop 收到停止信号后退出。
func TestReportStatusLoopStopsOnSignal(t *testing.T) {
	cfg := &config.ProcessConfig{Name: "rsl-test", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := process.NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		reportStatusLoop(pm, stopCh)
		close(done)
	}()

	// 立即发送停止信号
	close(stopCh)

	select {
	case <-done:
		// reportStatusLoop 正常退出
	case <-time.After(3 * time.Second):
		t.Fatal("reportStatusLoop 收到停止信号后 3 秒内未退出")
	}
}

// TestControllerStatusFreshAfterWrite 验证新写入的状态文件判为新鲜。
func TestControllerStatusFreshAfterWrite(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.ProcessConfig{Name: "fresh-test", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := process.NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	path := filepath.Join(dir, StatusFileName)
	sw := NewStatusWriter(pm, path, "test.yml")
	sw.WriteNow()

	st := ReadControllerStatus(dir)
	if st == nil {
		t.Fatal("状态文件应可读取")
	}
	if !st.IsFresh() {
		t.Fatal("刚写入的状态应为新鲜")
	}
	if st.ControllerPid != os.Getpid() {
		t.Fatalf("controllerPid = %d, want %d", st.ControllerPid, os.Getpid())
	}
}
