package control

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/service"
)

// queryOperations 返回需要运行中的控制器应答的全部命令。
func queryOperations(configFile string) map[string]func(dir string) int {
	operations := map[string]func(dir string) int{
		"status": RunStatusOperation,
		"reload": func(dir string) int { return RunReloadOperation(configFile, false, dir) },
	}
	for _, action := range ProcessActionNames() {
		name := "a"
		if ValidateProcessAction(action, name) != nil {
			name = ""
		}
		operations["ctl "+action] = func(dir string) int { return RunProcessOperation(dir, action, name) }
	}
	return operations
}

// 控制器在运行却得不到应答时，各命令要说清是哪一种情形。说成“未运行”会让人再去启动一个控制器。
func TestCommandsExplainWhyControllerIsUnavailable(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pid := startHelper(t, self).Process.Pid
	for name, tc := range map[string]struct {
		locked bool
		state  string // 状态文件中的控制器状态；空表示没有状态文件
		want   string
	}{
		"never started":      {false, "", "进程控制器未运行，可用 start 启动"},
		"crashed":            {false, "RUNNING", "进程控制器未运行，可用 start 启动"},
		"interactive":        {true, "RUNNING", fmt.Sprintf("控制器（PID %d）正在运行，但没有响应本机 RPC：前台交互模式不提供 RPC", pid)},
		"starting":           {true, "STARTING", fmt.Sprintf("控制器（PID %d）正在启动", pid)},
		"stopping":           {true, "STOPPING", fmt.Sprintf("控制器（PID %d）正在关闭", pid)},
		"locked, no status":  {true, "", "实例锁被占用"},
		"locked, old status": {true, "STOPPED", "实例锁被占用"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.locked {
				holdInstanceLock(t, dir)
			}
			if tc.state != "" {
				writeStatus(t, dir, app.ControllerStatus{ControllerPid: pid, State: tc.state, UpdatedAt: time.Now()})
			}
			for command, run := range queryOperations("processes.yml") {
				var code int
				stdout, stderr := captureOutput(t, func() { code = run(dir) })
				requireOutput(t, command, code, ExitError, stderr, "错误：", tc.want)
				if tc.locked && strings.Contains(stdout+stderr, "未运行") {
					t.Errorf("%s: 控制器在运行，却报告未运行:\n%s", command, stdout+stderr)
				}
				if snapshot := command == "status" && tc.state != ""; strings.Contains(stdout, "最后监控快照: state="+tc.state) != snapshot {
					t.Errorf("%s: stdout = %q", command, stdout)
				}
			}
		})
	}
}

// 连接失败的原因不是“没有监听者”时必须原样说出来，例如管道被另一个用户抢先创建。
func TestUnavailableMessageKeepsUnexpectedReason(t *testing.T) {
	dir := t.TempDir()
	foreign := errors.New("本机 RPC 管道由其他用户创建，拒绝连接")
	if got := unavailableMessage(dir, foreign); !strings.Contains(got, "未运行") || !strings.Contains(got, foreign.Error()) {
		t.Errorf("message = %q", got)
	}
	_, absent := rpcCall(dir, "ping", "", 5*time.Second)
	if !localrpc.NotListening(absent) {
		t.Errorf("NotListening(%v) = false", absent)
	}
	if got := unavailableMessage(dir, absent); strings.Contains(got, "（") {
		t.Errorf("message = %q", got)
	}
	if got := unavailableMessage(dir, os.ErrPermission); got != rpcDeniedMessage {
		t.Errorf("message = %q", got)
	}
}

// 失去响应的控制器：ctl 的时限有几分钟，不能等满才报告。
func TestProcessOperationProbesBeforeLongWait(t *testing.T) {
	previous := rpcCall
	defer func() { rpcCall = previous }()
	for _, action := range []string{"start", "stop", "restart", "stop-all", "status"} {
		var methods []string
		rpcCall = func(_, method, _ string, timeout time.Duration) (localrpc.Response, error) {
			methods = append(methods, method)
			if timeout > rpcProbeTimeout {
				t.Errorf("ctl %s: %s waits %s", action, method, timeout)
			}
			return localrpc.Response{}, os.ErrDeadlineExceeded
		}
		name := "a"
		if ValidateProcessAction(action, name) != nil {
			name = ""
		}
		var code int
		_, stderr := captureOutput(t, func() { code = RunProcessOperation(t.TempDir(), action, name) })
		if code != ExitError || len(methods) != 1 || methods[0] != "ping" || !strings.Contains(stderr, os.ErrDeadlineExceeded.Error()) {
			t.Errorf("ctl %s: code = %d, methods = %v, stderr = %q", action, code, methods, stderr)
		}
	}

	// 应答了 ping 之后才中断的请求可能已经在执行，不能说成控制器没有运行。
	rpcCall = func(_, method, _ string, _ time.Duration) (localrpc.Response, error) {
		if method == "ping" {
			return localrpc.Response{OK: true}, nil
		}
		return localrpc.Response{}, os.ErrDeadlineExceeded
	}
	var code int
	_, stderr := captureOutput(t, func() { code = RunProcessOperation(t.TempDir(), "restart", "a") })
	requireOutput(t, "ctl restart", code, ExitError, stderr, "重启请求未完成", "可能仍在处理")
}

// 同时执行的两条 stop --force：后到的发现控制器已被终止，接着清理即可，不能说它“身份校验失败”。
func TestKillControllerThatIsAlreadyGone(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := startHelper(t, self)
	_ = helper.Process.Kill()
	waitGone(helper.Process.Pid)
	cleaned := stubCleanup(t)
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
	var code int
	stdout, stderr := captureOutput(t, func() {
		code = killController(&localrpc.StatusPayload{ControllerPID: helper.Process.Pid, ConfigFile: configFile}, configFile, true, t.TempDir())
	})
	requireOutput(t, "stop --force", code, ExitOK, stdout+stderr)
	if !*cleaned {
		t.Error("没有清理受管进程")
	}
}

func TestProbeInstanceLock(t *testing.T) {
	dir := t.TempDir()
	expect := func(step string, want bool) {
		t.Helper()
		if locked, err := probeInstanceLock(dir); locked != want || err != nil {
			t.Errorf("%s: locked = %v, err = %v", step, locked, err)
		}
	}
	expect("no controller has ever run", false)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("probing created %v", entries)
	}
	lock := holdInstanceLock(t, dir)
	expect("held", true)
	expect("held, probed again", true)
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	expect("released", false)
}

// 打不开锁文件时既不能说控制器在运行，也不能说它没有运行。
func TestUnreadableInstanceLockIsNotReportedAsStopped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, app.LockFileName)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	denyRead(t, path)
	if locked, err := probeInstanceLock(dir); err == nil {
		t.Fatalf("locked = %v without an error", locked)
	}
	var code int
	_, stderr := captureOutput(t, func() { code = RunStatusOperation(dir) })
	requireOutput(t, "status", code, ExitError, stderr, "无法判断进程控制器是否在运行", "root")
	if strings.Contains(stderr, "未运行") {
		t.Errorf("stderr = %q", stderr)
	}
}

// 控制器属于其他用户、它的 PID 也确认不了：再等也不会有权限，stop 与 restart 应立即说明原因。
func TestDeniedStopDoesNotWait(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	for name, force := range map[string]bool{"without force": false, "force": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
			holdInstanceLock(t, dir)
			stubRPCDenied(t)
			cleaned := stubCleanup(t)
			started := time.Now()
			var code int
			stdout, stderr := captureOutput(t, func() { code = RunStopOperation(configFile, true, dir, force) })
			requireDenied(t, "stop", code, stdout, stderr)
			stdout, stderr = captureOutput(t, func() { code = RunRestartOperation(configFile, true, dir, force) })
			requireDenied(t, "restart", code, stdout, stderr)
			if elapsed := time.Since(started); elapsed > lockSettleTimeout/2 {
				t.Errorf("took %s", elapsed)
			}
			if *cleaned {
				t.Error("无权连接控制器时仍清理了受管进程")
			}
		})
	}
}
