package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

func TestStatusWriterRoundTripAndFreshness(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.ProcessConfig{Name: "demo", DisplayName: "演示", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := process.NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	path := filepath.Join(dir, StatusFileName)
	sw := NewStatusWriter(pm, path, "processes.yml")
	sw.WriteNow()

	st := ReadControllerStatus(dir)
	if st == nil {
		t.Fatal("status file should be readable")
	}
	if st.State != "STARTING" {
		t.Fatalf("initial state = %s, want STARTING", st.State)
	}

	sw.SetState("RUNNING")
	sw.WriteNow()
	st = ReadControllerStatus(dir)
	if st == nil {
		t.Fatal("status file should be readable after RUNNING")
	}
	if st.State != "RUNNING" || st.ControllerPid != os.Getpid() {
		t.Fatalf("unexpected status: %+v", st)
	}
	if len(st.Processes) != 1 || st.Processes[0].Name != "demo" || st.Processes[0].Status != "STOPPED" {
		t.Fatalf("unexpected processes: %+v", st.Processes)
	}
	if !st.IsFresh() {
		t.Fatal("freshly written status should be fresh")
	}

	sw.WriteFinal()
	st = ReadControllerStatus(dir)
	if st == nil || st.State != "STOPPED" {
		t.Fatalf("final status should be STOPPED, got %+v", st)
	}

	// 过期判定
	st.UpdatedAt = time.Now().Add(-time.Minute)
	if st.IsFresh() {
		t.Fatal("stale status should not be fresh")
	}
}
