package process

import (
	"runtime"
	"testing"
	"time"

	"process-controller-go/config"
	"process-controller-go/model"
)

// longRunningCommand 返回一个跨平台的长时间运行命令。
func longRunningCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return "ping", []string{"-t", "127.0.0.1"}
	}
	return "sleep", []string{"300"}
}

func TestStartAndStopProcess(t *testing.T) {
	cmd, args := longRunningCommand()
	cfg := &config.ProcessConfig{
		Name:    "test-proc",
		Command: cmd,
		Args:    args,
	}
	cfg.ApplyDefaults()

	pm := NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	if !pm.StartProcess("test-proc") {
		t.Fatal("failed to start process")
	}

	p := pm.GetProcess("test-proc")
	if p.GetStatus() != model.Running {
		t.Fatalf("status = %s, want RUNNING", p.GetStatus())
	}
	if !p.IsAlive() {
		t.Fatal("process should be alive after start")
	}
	if p.GetPid() <= 0 {
		t.Fatal("pid should be positive")
	}

	if !pm.StopProcess("test-proc") {
		t.Fatal("failed to stop process")
	}

	time.Sleep(300 * time.Millisecond)
	if p.GetStatus() != model.Stopped {
		t.Fatalf("status = %s, want STOPPED", p.GetStatus())
	}
	if p.IsAlive() {
		t.Fatal("process should not be alive after stop")
	}
}

func TestRestartProcess(t *testing.T) {
	cmd, args := longRunningCommand()
	cfg := &config.ProcessConfig{
		Name:    "test-proc",
		Command: cmd,
		Args:    args,
	}
	cfg.ApplyDefaults()

	pm := NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	if !pm.StartProcess("test-proc") {
		t.Fatal("failed to start process")
	}
	oldPid := pm.GetProcess("test-proc").GetPid()

	if !pm.RestartProcess("test-proc") {
		t.Fatal("failed to restart process")
	}

	time.Sleep(300 * time.Millisecond)
	p := pm.GetProcess("test-proc")
	if p.GetStatus() != model.Running {
		t.Fatalf("status = %s, want RUNNING after restart", p.GetStatus())
	}
	if p.GetPid() == oldPid {
		t.Fatalf("pid should have changed after restart (old=%d, new=%d)", oldPid, p.GetPid())
	}

	// 清理
	pm.StopProcess("test-proc")
}
