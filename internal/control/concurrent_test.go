package control

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/service"
	"procctl/model"
	"procctl/process"
)

// runTogether 同时执行多个操作，返回各自的退出码和合并后的输出。
func runTogether(t *testing.T, operations ...func() int) ([]int, string) {
	t.Helper()
	codes := make([]int, len(operations))
	stdout, stderr := captureOutput(t, func() {
		done := make(chan struct{})
		for index, operation := range operations {
			go func() { codes[index] = operation(); done <- struct{}{} }()
		}
		for range operations {
			<-done
		}
	})
	return codes, stdout + stderr
}

// 两处同时执行 start（部署脚本与登录脚本）：只会有一个控制器，两条命令都等到它就绪并报告成功。
// 同时执行 stop 也一样：后到的等前一个停完，而不是报告“控制器没有响应”或“无法获取实例锁”。
func TestConcurrentStartAndStop(t *testing.T) {
	p := newProduct(t)
	p.write(t, "db", "web")
	start := func() int { return RunStartOperation(p.config, p.dir) }
	stop := func() int { return RunStopOperation(p.config, false, p.dir, false) }
	for round := range 3 {
		codes, output := runTogether(t, start, start, start)
		for _, code := range codes {
			if code != ExitOK {
				t.Fatalf("round %d: start = %v\n%s", round, codes, output)
			}
		}
		controller, processes := p.pids(t)
		if codes, output = runTogether(t, stop, stop, stop); codes[0] != ExitOK || codes[1] != ExitOK || codes[2] != ExitOK {
			t.Fatalf("round %d: stop = %v\n%s", round, codes, output)
		}
		if model.IsPidAlive(controller) || model.IsPidAlive(processes["db"]) || model.IsPidAlive(processes["web"]) {
			t.Fatalf("round %d: something is still running", round)
		}
	}
}

// 实例锁由另一条命令短暂占用（离线清理）时，stop 等它结束。
func TestStopWaitsForOfflineCleanup(t *testing.T) {
	p := newProduct(t)
	p.write(t, "web")
	lock := holdInstanceLock(t, p.dir)
	time.AfterFunc(500*time.Millisecond, func() { _ = lock.Unlock() })
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation(p.config, false, p.dir, false) })
	requireOutput(t, "stop", code, ExitOK, stdout+stderr, "控制器未运行")
}

// 前台交互模式的控制器不提供 RPC：start 在拉起第二个之前就说明原因。
func TestStartNextToUnresponsiveController(t *testing.T) {
	p := newProduct(t)
	p.write(t, "web")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	holdInstanceLock(t, p.dir)
	helper := startHelper(t, self)
	writeStatus(t, p.dir, app.ControllerStatus{ControllerPid: helper.Process.Pid, State: "RUNNING", ConfigFile: p.config, UpdatedAt: time.Now()})
	started := time.Now()
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStartOperation(p.config, p.dir) })
	requireOutput(t, "start", code, ExitError, stdout+stderr,
		"未启动新的控制器", fmt.Sprintf("控制器（PID %d）正在运行", helper.Process.Pid), "前台交互模式")
	if strings.Contains(stdout+stderr, "正在启动进程控制器") {
		t.Errorf("start 仍拉起了一个控制器:\n%s", stdout+stderr)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("start took %s", elapsed)
	}
}

// 等待时限内进程还没就绪：控制器在后台继续启动，start 用专门的退出码说明，而不是报告失败。
func TestStartTimeoutWhileProcessesAreStarting(t *testing.T) {
	p := newProduct(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf(`version: 2
processes:
  - name: slow
    exec: {command: '%s', args: ['-test.run=^TestControlHelperProcess$'], environment: {GO_CONTROL_HELPER: '1'}}
    restart: {policy: never}
    health: {type: tcp, address: '127.0.0.1:1', initialDelay: 10m}
    shutdown: {timeout: 200ms}
`, exe)
	if err := os.WriteFile(p.config, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	previous := startWaitTimeout
	startWaitTimeout = 3 * time.Second
	defer func() { startWaitTimeout = previous }()
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStartOperation(p.config, p.dir) })
	requireOutput(t, "start", code, ExitStillStarting, stdout+stderr, "启动编排仍未完成", "slow(STARTING)")
	// 仍在启动的控制器可以立即停止。
	stdout, stderr = captureOutput(t, func() { code = RunStopOperation(p.config, false, p.dir, false) })
	requireOutput(t, "stop", code, ExitOK, stdout+stderr, "已停止")
}

// procctl stop web 想停的是一个进程：不能把 web 当作无效的配置文件忽略掉，照样停掉整个产品。
func TestStopWithInvalidConfigChangesNothing(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	controller := startHelper(t, exe)
	broken := writeTestConfig(t, "version: 2\nprocesses: [\n")
	dir, fake := startFakeController(t, func(request localrpc.Request) localrpc.Response {
		if request.Method == "shutdown" {
			return localrpc.Response{Error: "拒绝关闭"}
		}
		return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{ControllerPID: controller.Process.Pid, State: "RUNNING", ConfigFile: broken}}
	})
	var code int
	for _, force := range []bool{false, true} {
		stderr := captureStderr(t, func() { code = RunStopOperation("web", true, dir, force) })
		requireOutput(t, "stop web", code, ExitError, stderr, "未停止任何进程", "procctl ctl stop")
	}
	if requests := fake.received(); len(requests) != 0 {
		t.Errorf("the controller was contacted: %+v", requests)
	}
	// 控制器正在使用的配置已被改坏：终止控制器之后就没法清理受管进程了。
	stderr := captureStderr(t, func() { code = RunStopOperation("processes.yml", false, dir, true) })
	requireOutput(t, "stop --force", code, ExitError, stderr, "未强制终止控制器", broken)
	if !model.IsPidAlive(controller.Process.Pid) {
		t.Error("the controller was killed")
	}
}

// 服务管理器会把被强制终止的控制器重新拉起，必须告诉用户怎样才能真正停下来。
func TestForcedStopOfServiceManagedController(t *testing.T) {
	stubServiceRegistration(t, testRegistration, true)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
	lock := holdInstanceLock(t, dir)
	controller := startHelper(t, self)
	writeStatus(t, dir, app.ControllerStatus{ControllerPid: controller.Process.Pid, State: "RUNNING", ConfigFile: configFile, UpdatedAt: time.Now()})
	go func() { waitGone(controller.Process.Pid); _ = lock.Unlock() }()
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation("processes.yml", false, dir, true) })
	requireOutput(t, "stop --force", code, ExitOK, stdout+stderr, "procctl-demo", testRegistration.StopHint)
}

// 关闭请求没能送达时，看控制器是不是本来就在关闭。
func TestControllerStopping(t *testing.T) {
	self, other := os.Getpid(), startHelper(t, os.Args[0]).Process.Pid
	for name, tc := range map[string]struct {
		pid    int
		status *app.ControllerStatus
		want   bool
	}{
		"exited":             {1 << 30, nil, true},
		"no record":          {self, nil, false},
		"running":            {self, &app.ControllerStatus{ControllerPid: self, State: "RUNNING"}, false},
		"stopping":           {self, &app.ControllerStatus{ControllerPid: self, State: "STOPPING"}, true},
		"stopped":            {self, &app.ControllerStatus{ControllerPid: self, State: "STOPPED"}, true},
		"another controller": {self, &app.ControllerStatus{ControllerPid: other, State: "STOPPED"}, false},
	} {
		dir := t.TempDir()
		if tc.status != nil {
			writeStatus(t, dir, *tc.status)
		}
		if got := controllerStopping(dir, tc.pid); got != tc.want {
			t.Errorf("%s: controllerStopping = %v, want %v", name, got, tc.want)
		}
	}
}

// 离线清理没能终止某个受管进程时必须报告失败并指名，不能让脚本以为都停下来了。
func TestCleanupReportsSurvivors(t *testing.T) {
	previous := cleanupSpecs
	defer func() { cleanupSpecs = previous }()
	cleanupSpecs = func(*process.PidRegistry, []config.ProcessSpec) {} // 什么也没能终止
	dir := t.TempDir()
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: web\n    exec: {command: dummy}\n")
	pid := startHelper(t, os.Args[0]).Process.Pid
	process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName)).Record("web", pid)
	var code int
	stderr := captureStderr(t, func() { code = runCleanupLocked(configFile, dir) })
	requireOutput(t, "cleanup", code, ExitError, stderr, "未能终止", fmt.Sprintf("web(PID %d)", pid))
	if !strings.Contains(stderr, "web") || instanceLocked(dir) {
		t.Errorf("the instance lock was not released: %s", stderr)
	}
}
