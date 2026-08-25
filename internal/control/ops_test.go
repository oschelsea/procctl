package control

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"procctl/internal/localrpc"
	"procctl/process"
)

func TestSameExecutableCurrentProcess(t *testing.T) {
	if !sameExecutable(os.Getpid()) {
		t.Fatal("current process executable identity should match")
	}
}

func TestStartProgressReporterOnlyLogsStateChanges(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	defer slog.SetDefault(previous)

	reporter := newStartProgressReporter()
	status := &localrpc.StatusPayload{
		ControllerPID: 100,
		Processes: []process.ProcessSnapshot{
			{
				Name:         "demo",
				DisplayName:  "示例服务",
				Enabled:      true,
				Phase:        process.PhaseStarting,
				DesiredState: process.DesiredUp,
				Health:       process.HealthUnknown,
				PID:          200,
				Generation:   1,
			},
		},
	}

	reporter.Report(status)
	if logged := output.String(); !strings.Contains(logged, "进程正在启动") || !strings.Contains(logged, "启动进度") {
		t.Fatalf("首次状态应输出启动日志，实际输出: %q", logged)
	}

	output.Reset()
	reporter.Report(status)
	if output.Len() != 0 {
		t.Fatalf("相同状态不应重复输出，实际输出: %q", output.String())
	}

	status.Processes[0].Generation = 2
	reporter.Report(status)
	if logged := output.String(); !strings.Contains(logged, "进程正在启动") || !strings.Contains(logged, "启动进度") {
		t.Fatalf("generation 变化后应重新输出状态，实际输出: %q", logged)
	}
}

func TestStartProgressReporterIgnoresDisabledProcesses(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	defer slog.SetDefault(previous)

	reporter := newStartProgressReporter()
	reporter.Report(&localrpc.StatusPayload{
		ControllerPID: 100,
		Processes: []process.ProcessSnapshot{
			{Name: "disabled", Enabled: false, Phase: process.PhaseStopped},
		},
	})

	if strings.Contains(output.String(), "进程等待启动调度") || strings.Contains(output.String(), "启动进度") {
		t.Fatalf("禁用进程不应计入启动进度，实际输出: %q", output.String())
	}
}
