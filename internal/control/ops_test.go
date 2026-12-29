package control

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/service"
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

// stubServiceRegistration 在测试期间替换服务登记查询结果。
func stubServiceRegistration(t *testing.T, registration service.Registration, registered bool) {
	t.Helper()
	previous := lookupServiceRegistration
	lookupServiceRegistration = func() (service.Registration, bool) { return registration, registered }
	t.Cleanup(func() { lookupServiceRegistration = previous })
}

// captureStderr 执行 fn 并返回期间写入标准错误的内容。
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = writer
	output := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(reader)
		output <- string(data)
	}()
	fn()
	os.Stderr = previous
	_ = writer.Close()
	text := <-output
	_ = reader.Close()
	return text
}

var testRegistration = service.Registration{
	Name:        "procctl-demo",
	StartHint:   "systemctl start procctl-demo",
	StopHint:    "systemctl stop procctl-demo",
	RestartHint: "systemctl restart procctl-demo",
}

// 产品目录登记为系统服务后，restart 不能再“停止后自行拉起独立守护进程”：
// 那样服务会显示已停止，而实际运行的是一个不受服务管理器管理的游离控制器。
// 拒绝必须发生在停止之前，否则产品会被留在停止状态。
func TestRestartRefusesBeforeStoppingWhenProductIsServiceManaged(t *testing.T) {
	stubServiceRegistration(t, testRegistration, true)
	dataDir := t.TempDir()

	var code int
	stderr := captureStderr(t, func() {
		code = RunRestartOperation("not-used.yml", true, dataDir, false)
	})

	if code == 0 {
		t.Fatal("restart of a service-managed product must fail instead of spawning a detached controller")
	}
	if !strings.Contains(stderr, testRegistration.Name) || !strings.Contains(stderr, testRegistration.RestartHint) {
		t.Fatalf("message should name the service and the service-manager command, got: %q", stderr)
	}
	// 停止/离线清理流程一旦开始就会在数据目录创建实例锁文件；目录保持为空说明没有执行任何停止动作。
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("restart touched the data directory before refusing: %v", entries)
	}
}

func TestServiceManagedMessagePointsStartToServiceManager(t *testing.T) {
	stubServiceRegistration(t, testRegistration, true)
	message, managed := serviceManagedMessage("start")
	if !managed {
		t.Fatal("registered product should be reported as service-managed")
	}
	if !strings.Contains(message, testRegistration.StartHint) || strings.Contains(message, testRegistration.RestartHint) {
		t.Fatalf("start should point to the start command only, got: %q", message)
	}
}

func TestServiceManagedMessageAbsentForUnregisteredProduct(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	if message, managed := serviceManagedMessage("restart"); managed || message != "" {
		t.Fatalf("unregistered product must keep the detached-daemon behaviour, got %q", message)
	}
}

// stop 等待控制器退出的时限必须覆盖控制器自身的优雅关闭预算，
// 否则关闭仍在正常进行时就会报“等待控制器退出超时”。
func TestStopWaitCoversControllerShutdownBudget(t *testing.T) {
	if stopWaitTimeout <= app.ShutdownBudget {
		t.Fatalf("stopWaitTimeout %s must exceed the controller shutdown budget %s", stopWaitTimeout, app.ShutdownBudget)
	}
}

// 未显式指定配置文件时，stop --force 与 restart 必须沿用运行中控制器加载的配置，
// 而不是 CLI 当前目录下的默认配置。
func TestEffectiveConfigFilePrefersRunningControllerUnlessExplicit(t *testing.T) {
	running := &localrpc.StatusPayload{ConfigFile: filepath.Join(t.TempDir(), "custom.yml")}
	cases := []struct {
		name           string
		cliConfig      string
		explicit       bool
		status         *localrpc.StatusPayload
		want           string
		fromController bool
	}{
		{"default yields to running controller", "processes.yml", false, running, running.ConfigFile, true},
		{"explicit config always wins", "other.yml", true, running, "other.yml", false},
		{"controller not running", "processes.yml", false, nil, "processes.yml", false},
		{"controller reports no config", "processes.yml", false, &localrpc.StatusPayload{}, "processes.yml", false},
		{"same file is not a switch", running.ConfigFile, false, running, running.ConfigFile, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, fromController := effectiveConfigFile(tc.cliConfig, tc.explicit, tc.status)
			if got != tc.want || fromController != tc.fromController {
				t.Fatalf("effectiveConfigFile = (%q, %v), want (%q, %v)", got, fromController, tc.want, tc.fromController)
			}
		})
	}
}

// 相对路径与其绝对形式指向同一个文件，不应被当成“控制器用的是另一份配置”。
func TestSameFilePathResolvesRelativePaths(t *testing.T) {
	abs, err := filepath.Abs("processes.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !sameFilePath("processes.yml", abs) {
		t.Fatalf("relative path and %q should be the same file", abs)
	}
	if sameFilePath("processes.yml", "config.yml") {
		t.Fatal("different files reported as the same")
	}
}

func snapshotFor(name string, phase process.Phase, desired process.DesiredState, health process.HealthState) process.ProcessSnapshot {
	return process.ProcessSnapshot{Name: name, Enabled: true, Phase: phase, DesiredState: desired, Health: health}
}

// start 的退出码必须反映进程的实际结果：以前只要控制器起来了就返回 0，
// 进程启动失败或仍在启动时脚本无从得知。
func TestStartOutcomeReflectsProcessState(t *testing.T) {
	ready := snapshotFor("api", process.PhaseRunning, process.DesiredUp, process.HealthHealthy)
	noHealthCheck := snapshotFor("worker", process.PhaseRunning, process.DesiredUp, process.HealthDisabled)
	failed := snapshotFor("db", process.PhaseFailed, process.DesiredUp, process.HealthUnknown)
	backoff := snapshotFor("cache", process.PhaseBackoff, process.DesiredUp, process.HealthUnknown)
	unhealthy := snapshotFor("gateway", process.PhaseRunning, process.DesiredUp, process.HealthUnhealthy)
	waiting := snapshotFor("web", process.PhaseWaitingDependency, process.DesiredUp, process.HealthUnknown)
	manual := snapshotFor("manual", process.PhaseStopped, process.DesiredDown, process.HealthUnknown)
	disabled := process.ProcessSnapshot{Name: "disabled", Enabled: false, Phase: process.PhaseStopped, DesiredState: process.DesiredUp}

	cases := []struct {
		name      string
		state     string
		processes []process.ProcessSnapshot
		wantCode  int
		mentions  []string
	}{
		{"all ready", "RUNNING", []process.ProcessSnapshot{ready, noHealthCheck}, ExitOK, nil},
		{"not-started and disabled processes are not failures", "RUNNING",
			[]process.ProcessSnapshot{ready, manual, disabled}, ExitOK, nil},
		{"failed process", "RUNNING", []process.ProcessSnapshot{ready, failed}, ExitProcessesNotReady, []string{"db(FAILED)"}},
		{"process waiting for retry", "RUNNING", []process.ProcessSnapshot{backoff}, ExitProcessesNotReady, []string{"cache(BACKOFF)"}},
		{"running but unhealthy", "RUNNING", []process.ProcessSnapshot{ready, unhealthy}, ExitProcessesNotReady,
			[]string{"gateway(RUNNING/UNHEALTHY)"}},
		{"orchestration still in progress", "STARTING", []process.ProcessSnapshot{ready, waiting}, ExitStillStarting,
			[]string{"web(WAITING_DEPENDENCY)"}},
		{"controller shutting down", "STOPPING", []process.ProcessSnapshot{ready}, ExitError, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, message := startOutcome(&localrpc.StatusPayload{State: tc.state, Processes: tc.processes})
			if code != tc.wantCode {
				t.Fatalf("exit code = %d (%s), want %d", code, message, tc.wantCode)
			}
			for _, want := range tc.mentions {
				if !strings.Contains(message, want) {
					t.Fatalf("message %q should mention %q", message, want)
				}
			}
			if strings.Contains(message, "api(") {
				t.Fatalf("ready process listed as not ready: %q", message)
			}
		})
	}
}

func TestStartExitCodesAreDistinctFromUsageError(t *testing.T) {
	codes := map[int]string{ExitOK: "ok", ExitError: "error", ExitProcessesNotReady: "not ready", ExitStillStarting: "still starting"}
	if len(codes) != 4 {
		t.Fatalf("start exit codes collide: %v", codes)
	}
	if _, taken := codes[2]; taken {
		t.Fatal("exit code 2 is reserved for command-line usage errors")
	}
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "processes.yml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidateConfigFileReportsProblemsLocally(t *testing.T) {
	if err := validateConfigFile(filepath.Join(t.TempDir(), "missing.yml")); err == nil {
		t.Fatal("a missing config file must be rejected")
	}
	if err := validateConfigFile(writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    unknownField: 1\n")); err == nil {
		t.Fatal("a config with unknown fields must be rejected")
	}
}

// 配置有误时 restart 不能先停后启：必须在停止之前发现问题，保持当前运行状态不变。
func TestRestartValidatesConfigBeforeStopping(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	dataDir := t.TempDir()
	broken := writeTestConfig(t, "version: 2\nprocesses: [\n")

	var code int
	stderr := captureStderr(t, func() {
		code = RunRestartOperation(broken, true, dataDir, false)
	})

	if code != ExitError {
		t.Fatalf("restart with a broken config returned %d, want %d", code, ExitError)
	}
	if !strings.Contains(stderr, "未执行重启") {
		t.Fatalf("message should say the restart was not performed, got: %q", stderr)
	}
	// 停止流程一旦开始就会在数据目录创建实例锁文件。
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("restart started stopping before validating the config: %v", entries)
	}
}
