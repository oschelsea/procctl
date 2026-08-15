package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

func TestParseArgsOperations(t *testing.T) {
	cases := []struct {
		args       []string
		operation  string
		configFile string
		daemon     bool
		force      bool
	}{
		{nil, "", "processes.yml", false, false},
		{[]string{"start"}, "start", "processes.yml", false, false},
		{[]string{"stop", "--force"}, "stop", "processes.yml", false, true},
		{[]string{"status"}, "status", "processes.yml", false, false},
		{[]string{"restart", "my.yml"}, "restart", "my.yml", false, false},
		{[]string{"my.yml", "--daemon"}, "", "my.yml", true, false},
	}
	for _, c := range cases {
		opts, err := parseArgs(c.args)
		if err != nil {
			t.Fatalf("parseArgs(%v) error: %v", c.args, err)
		}
		if opts.operation != c.operation || opts.configFile != c.configFile ||
			opts.daemonMode != c.daemon || opts.force != c.force {
			t.Fatalf("parseArgs(%v) = %+v, want operation=%q config=%q daemon=%v force=%v",
				c.args, opts, c.operation, c.configFile, c.daemon, c.force)
		}
	}

	if _, err := parseArgs([]string{"--unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
}

func TestControlCommandWrite(t *testing.T) {
	dir := t.TempDir()
	if err := writeControlCommand(dir, "shutdown"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, controlFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "shutdown\n" {
		t.Fatalf("control file content = %q", string(data))
	}
}

func TestStatusWriterRoundTripAndFreshness(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.ProcessConfig{Name: "demo", DisplayName: "演示", Command: "dummy"}
	cfg.ApplyDefaults()
	pm := process.NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})

	path := filepath.Join(dir, statusFileName)
	sw := newStatusWriter(pm, path, "processes.yml")
	sw.WriteNow()

	st := readControllerStatus(dir)
	if st == nil {
		t.Fatal("status file should be readable")
	}
	if st.State != "STARTING" {
		t.Fatalf("initial state = %s, want STARTING", st.State)
	}

	sw.SetState("RUNNING")
	sw.WriteNow()
	st = readControllerStatus(dir)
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
	st = readControllerStatus(dir)
	if st == nil || st.State != "STOPPED" {
		t.Fatalf("final status should be STOPPED, got %+v", st)
	}

	// 过期判定
	st.UpdatedAt = time.Now().Add(-time.Minute)
	if st.IsFresh() {
		t.Fatal("stale status should not be fresh")
	}
}
