package control

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/service"
	"procctl/model"
	"procctl/process"
)

// writeSlowStopping 写出停止要用满 shutdown.timeout 的配置：关闭命令与受管进程一样长驻不退。
func (p *product) writeSlowStopping(t *testing.T, timeout time.Duration) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`version: 2
processes:
  - name: slow
    exec: {command: '%[1]s', args: ['-test.run=^TestControlHelperProcess$'], environment: {GO_CONTROL_HELPER: '1'}}
    restart: {policy: never}
    health: {type: disabled}
    shutdown: {command: '%[1]s', args: ['-test.run=^TestControlHelperProcess$'], timeout: %[2]s}
`, exe, timeout)
	if err := os.WriteFile(p.config, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// beginShutdown 让控制器开始关闭，并等到它不再应答 RPC（仍在停止受管进程）。
func (p *product) beginShutdown(t *testing.T) (controller int, processes map[string]int) {
	t.Helper()
	controller, processes = p.pids(t)
	if response, err := rpcCall(p.dir, "shutdown", "", 5*time.Second); err != nil || !response.OK {
		t.Fatalf("shutdown = %+v, %v", response, err)
	}
	for deadline := time.Now().Add(10 * time.Second); runningControllerStatus(p.dir) != nil; {
		if time.Now().After(deadline) {
			t.Fatal("RPC is still available")
		}
	}
	if !model.IsPidAlive(controller) {
		t.Fatal("the controller exited before the test could observe it stopping")
	}
	return controller, processes
}

// 控制器关闭一开始就停止了 RPC，停完受管进程可能还要很久。这段时间里再执行 stop、start、restart，
// 都要认出它正在关闭，而不是报告“没有响应，可用 --force 强制终止”，诱导用户打断正常的关闭。
func TestOperationsWhileControllerIsStopping(t *testing.T) {
	p := newProduct(t)
	p.writeSlowStopping(t, 3*time.Second)
	run := func(step string, want int, operation func() int, fragments ...string) string {
		t.Helper()
		var code int
		stdout, stderr := captureOutput(t, func() { code = operation() })
		requireOutput(t, step, code, want, stdout+stderr, fragments...)
		return stdout + stderr
	}
	start := func() int { return RunStartOperation(p.config, p.dir) }

	run("start", ExitOK, start, "均已就绪")
	controller, processes := p.beginShutdown(t)
	run("start while stopping", ExitError, start, "正在关闭", fmt.Sprint(controller))
	output := run("stop while stopping", ExitOK, func() int { return RunStopOperation(p.config, false, p.dir, false) }, "正在关闭", "控制器及受管进程已停止")
	if strings.Contains(output, "--force") {
		t.Errorf("stop suggests --force during a normal shutdown:\n%s", output)
	}
	if model.IsPidAlive(controller) || model.IsPidAlive(processes["slow"]) {
		t.Error("stop returned before everything had exited")
	}

	// restart 等旧控制器关闭完毕，再用它原来的配置启动。
	run("start again", ExitOK, start)
	controller, _ = p.beginShutdown(t)
	p.write(t, "web") // 新控制器读到的是停止得快的配置
	run("restart while stopping", ExitOK, func() int { return RunRestartOperation("processes.yml", false, p.dir, false) },
		"沿用控制器当前使用的配置", p.config, "均已就绪")
	if replaced, _ := p.pids(t); replaced == controller || model.IsPidAlive(controller) {
		t.Errorf("controller %d was not replaced: %d", controller, replaced)
	}
	run("stop", ExitOK, func() int { return RunStopOperation(p.config, false, p.dir, false) }, "已停止")
}

// 控制器退出不等于受管进程都已停止：它可能在关闭途中被强制结束。stop 要核对登记，把剩下的清理完。
func TestStopCleansUpWhatTheControllerLeftBehind(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exitFile := filepath.Join(t.TempDir(), "exit")
	controller := startHelper(t, exe, "GO_CONTROL_EXIT_FILE="+exitFile)
	managed, unrelated := startHelper(t, exe), startHelper(t, exe)
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: web\n    exec: {command: dummy}\n    shutdown: {timeout: 200ms}\n")
	dir, _ := startFakeController(t, func(request localrpc.Request) localrpc.Response {
		if request.Method == "shutdown" {
			_ = os.WriteFile(exitFile, nil, 0o644) // 不停止受管进程就退出
		}
		return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{ControllerPID: controller.Process.Pid, State: "RUNNING", ConfigFile: configFile}}
	})
	process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName)).Record("web", managed.Process.Pid)

	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation("processes.yml", false, dir, false) })
	requireOutput(t, "stop", code, ExitOK, stderr, "继续清理", fmt.Sprintf("web(PID %d)", managed.Process.Pid))
	if strings.Contains(stdout, "控制器及受管进程已停止") {
		t.Errorf("stop claimed that everything had been stopped by the controller:\n%s", stdout)
	}
	if !waitGone(managed.Process.Pid) {
		t.Error("the managed process survived stop")
	}
	if !model.IsPidAlive(unrelated.Process.Pid) {
		t.Error("an unrelated process was killed")
	}
	if records := process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName)).All(); len(records) != 0 {
		t.Errorf("registry = %+v", records)
	}
}

// start 等待期间按阶段输出进展：正常推进用 INFO，等待重试用 WARN，失败用 ERROR 并带上原因。
func TestStartProgressMessages(t *testing.T) {
	previous := slog.Default()
	defer slog.SetDefault(previous)
	for _, tc := range []struct {
		phase  process.Phase
		health process.HealthState
		err    string
		want   []string
	}{
		{process.PhaseStopped, process.HealthDisabled, "", []string{"level=INFO", "等待启动调度"}},
		{process.PhaseWaitingDependency, process.HealthUnknown, "", []string{"level=INFO", "正在等待依赖"}},
		{process.PhaseStarting, process.HealthUnknown, "", []string{"level=INFO", "正在启动"}},
		{process.PhaseRunning, process.HealthHealthy, "", []string{"level=INFO", "进程已就绪"}},
		{process.PhaseRunning, process.HealthDisabled, "", []string{"level=INFO", "进程已就绪"}},
		{process.PhaseRunning, process.HealthUnhealthy, "", []string{"level=INFO", "等待健康检查"}},
		{process.PhaseBackoff, process.HealthUnknown, "端口被占用", []string{"level=WARN", "等待自动重试", "端口被占用"}},
		{process.PhaseFailed, process.HealthUnknown, "退出码 1", []string{"level=ERROR", "启动失败", "退出码 1"}},
		{process.PhaseStopFailed, process.HealthUnknown, "超时", []string{"level=ERROR", "启动失败"}},
		{process.PhaseStopping, process.HealthUnknown, "", []string{"level=INFO", "正在停止"}},
		{process.Phase("FUTURE"), process.HealthUnknown, "", []string{"level=INFO", "状态更新", "FUTURE"}},
	} {
		var output bytes.Buffer
		slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
		logStartProcessState(process.ProcessSnapshot{Name: "web", Phase: tc.phase, Health: tc.health, LastError: tc.err, PID: 7})
		line := output.String()
		for _, fragment := range append(tc.want, "name=web") {
			if !strings.Contains(line, fragment) {
				t.Errorf("%s/%s: log lacks %q: %s", tc.phase, tc.health, fragment, line)
			}
		}
		if strings.Contains(line, "err=") != (tc.err != "") {
			t.Errorf("%s: unexpected error attribute: %s", tc.phase, line)
		}
	}
}

// 控制器拒绝请求时把它给出的原因带给用户，退出码为 1。
func TestProcessOperationReportsControllerErrors(t *testing.T) {
	dir, _ := startFakeController(t, func(localrpc.Request) localrpc.Response { return localrpc.Response{Error: "内部错误"} })
	for _, args := range [][2]string{{"status", ""}, {"status", "web"}, {"start", "web"}, {"stop", "web"}, {"restart", "web"}, {"stop-all", ""}} {
		var code int
		stderr := captureStderr(t, func() { code = RunProcessOperation(dir, args[0], args[1]) })
		requireOutput(t, strings.Join(args[:], " "), code, ExitError, stderr, "内部错误")
	}
}

// 控制器正在关闭却迟迟不退出：不带 --force 的 stop 等到时限后如实报告并提示 --force，既不终止它，也不清理受管进程。
func TestStopReportsTimeoutWhenStoppingControllerDoesNotExit(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	previous := stopWaitTimeout
	stopWaitTimeout = 700 * time.Millisecond
	defer func() { stopWaitTimeout = previous }()
	cleaned := stubCleanup(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
	holdInstanceLock(t, dir)
	pid := startHelper(t, self).Process.Pid
	writeStatus(t, dir, app.ControllerStatus{ControllerPid: pid, State: "STOPPING", ConfigFile: configFile, UpdatedAt: time.Now()})

	var code int
	started := time.Now()
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation(configFile, true, dir, false) })
	requireOutput(t, "stop", code, ExitError, stdout+stderr, "正在关闭，等待它退出", "等待控制器退出超时", "--force")
	if elapsed := time.Since(started); elapsed < stopWaitTimeout {
		t.Errorf("stop gave up after %s, before the %s limit", elapsed, stopWaitTimeout)
	}
	if !model.IsPidAlive(pid) {
		t.Error("the controller was terminated without --force")
	}
	if *cleaned {
		t.Error("managed processes were cleaned up although the controller is still running")
	}
}
