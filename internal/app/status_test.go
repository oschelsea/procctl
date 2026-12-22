package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

func TestStatusWriterRoundTripAndFreshness(t *testing.T) {
	dir := t.TempDir()
	controller := newAppTestController(t, appTestSpec("demo", "演示"))

	path := filepath.Join(dir, StatusFileName)
	sw := NewStatusWriter(controller, path, "processes.yml")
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

// appTestSpec 返回不会真实启动的最小合法进程配置。
func appTestSpec(name, displayName string) config.ProcessSpec {
	return config.ProcessSpec{
		Name:        name,
		DisplayName: displayName,
		Enabled:     true,
		Exec:        config.ExecSpec{Command: "dummy", WorkingDir: "."},
		Restart: config.RestartSpec{
			Policy:       config.RestartNever,
			MaxAttempts:  0,
			InitialDelay: time.Second,
			MaxDelay:     time.Minute,
			Multiplier:   2,
		},
		Health:   config.HealthSpec{Type: config.HealthDisabled},
		Shutdown: config.ShutdownSpec{Timeout: time.Second},
	}
}

func newAppTestController(t *testing.T, specs ...config.ProcessSpec) *process.Controller {
	t.Helper()
	controller, err := process.NewController(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		controller.Shutdown(ctx)
	})
	return controller
}

// 状态文件中从未启动过的进程不应带有零值时间占位。
func TestProcessStatusEntryOmitsZeroTimes(t *testing.T) {
	data, err := json.Marshal(ProcessStatusEntry{Name: "never-started"})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"startedAt", "nextRestartAt"} {
		if strings.Contains(string(data), field) {
			t.Fatalf("zero time leaked into status JSON (%s): %s", field, data)
		}
	}
}
