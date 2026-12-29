package control

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"procctl/config"
	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/service"
	"procctl/model"
	"procctl/process"
)

// stubRPCDenied 让本机 RPC 一律以“权限不足”失败：相当于控制器以其他用户或更高权限运行
// （登记为系统服务后由服务管理器以 LocalSystem/root 启动），当前用户打不开它的管道或套接字。
// 返回的函数给出至今收到的方法名。
func stubRPCDenied(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	previous := rpcCall
	rpcCall = func(dir, method, name string, timeout time.Duration) (localrpc.Response, error) {
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
		// 与真实传输层返回的形态一致：系统调用的拒绝访问错误，外面可能再包一层。
		return localrpc.Response{}, fmt.Errorf("连接本机 RPC 失败: %w", &fs.PathError{Op: "open", Path: "procctl.sock", Err: syscall.EACCES})
	}
	t.Cleanup(func() { rpcCall = previous })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), methods...)
	}
}

// stubCleanup 记录清理是否被调用；权限不足时既连不上控制器，也不该去终止它的受管进程。
func stubCleanup(t *testing.T) *bool {
	t.Helper()
	called := false
	previous := cleanupSpecs
	cleanupSpecs = func(*process.PidRegistry, []config.ProcessSpec) { called = true }
	t.Cleanup(func() { cleanupSpecs = previous })
	return &called
}

func requireDenied(t *testing.T, step string, code int, stdout, stderr string, forbidden ...string) {
	t.Helper()
	requireOutput(t, step, code, ExitError, stderr, rpcDeniedMessage)
	for _, fragment := range forbidden {
		if strings.Contains(stdout+stderr, fragment) {
			t.Errorf("%s: 输出不应包含 %q:\n%s", step, fragment, stdout+stderr)
		}
	}
}

func TestRPCDeniedRecognizesPermissionErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"nil":             {nil, false},
		"not running":     {fmt.Errorf("本机 RPC 管道不存在（控制器未运行）: %w", fs.ErrNotExist), false},
		"timeout":         {os.ErrDeadlineExceeded, false},
		"permission":      {fs.ErrPermission, true},
		"errno":           {syscall.EACCES, true},
		"wrapped errno":   {fmt.Errorf("dial: %w", &os.PathError{Op: "open", Path: "pipe", Err: syscall.EACCES}), true},
		"syscall wrapper": {os.NewSyscallError("connect", syscall.EACCES), true},
	} {
		if got := rpcDenied(tc.err); got != tc.want {
			t.Errorf("%s: rpcDenied(%v) = %v, want %v", name, tc.err, got, tc.want)
		}
	}
	// 提示必须说明原因和出路，而不是笼统的“未运行”。
	for _, fragment := range []string{"没有权限", "系统服务", "同一用户", "管理员", "root"} {
		if !strings.Contains(rpcDeniedMessage, fragment) {
			t.Errorf("提示缺少 %q: %s", fragment, rpcDeniedMessage)
		}
	}
}

// 控制器在运行、但当前用户无权连接它时，stop 不能说它“没有响应”并建议 --force，
// 更不能在 --force 下终止它或清理它的受管进程：这些当前用户都无权做，也不该做。
func TestStopReportsPermissionDeniedInsteadOfUnresponsive(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, force := range map[string]bool{"without force": false, "force": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
			holdInstanceLock(t, dir)
			pid := startHelper(t, self).Process.Pid
			writeStatus(t, dir, app.ControllerStatus{ControllerPid: pid, State: "RUNNING", ConfigFile: configFile, UpdatedAt: time.Now()})
			methods := stubRPCDenied(t)
			cleaned := stubCleanup(t)

			var code int
			stdout, stderr := captureOutput(t, func() { code = RunStopOperation("processes.yml", false, dir, force) })
			requireDenied(t, "stop", code, stdout, stderr, "--force", "没有响应", "强制终止", "未运行")
			if !model.IsPidAlive(pid) {
				t.Error("无权连接的控制器被终止了")
			}
			if *cleaned {
				t.Error("无权连接控制器时仍清理了受管进程")
			}
			for _, method := range methods() {
				if method == "shutdown" {
					t.Error("不应再发送关闭请求")
				}
			}

			stdout, stderr = captureOutput(t, func() { code = RunRestartOperation(configFile, true, dir, force) })
			requireDenied(t, "restart", code, stdout, stderr, "正在启动进程控制器", "强制终止")
			if !model.IsPidAlive(pid) {
				t.Error("restart 终止了无权连接的控制器")
			}
		})
	}
}

// 探测不到实例锁（例如锁文件同样无权打开）时，stop 也不能当作“控制器未运行”去清理受管进程。
func TestStopDoesNotCleanUpWhenControllerIsDenied(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	dir := t.TempDir()
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
	stubRPCDenied(t)
	cleaned := stubCleanup(t)
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation(configFile, true, dir, false) })
	requireDenied(t, "stop", code, stdout, stderr, "控制器未运行", "清理可能残留的进程")
	if *cleaned {
		t.Error("无权连接控制器时仍清理了受管进程")
	}
}

// start、status、reload 与 ctl 各操作：给出权限说明，而不是“未运行”，也不另起一个控制器。
func TestCommandsReportPermissionDenied(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
	operations := map[string]func(dir string) int{
		"start":  func(dir string) int { return RunStartOperation(configFile, dir) },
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
	for name, run := range operations {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			methods := stubRPCDenied(t)
			var code int
			started := time.Now()
			stdout, stderr := captureOutput(t, func() { code = run(dir) })
			requireDenied(t, name, code, stdout, stderr, "未运行", "正在启动进程控制器", "RPC 不可用")
			if len(methods()) != 1 {
				t.Errorf("权限不足后不应继续请求: %v", methods())
			}
			if elapsed := time.Since(started); elapsed > 5*time.Second {
				t.Errorf("用了 %s 才报告权限不足", elapsed)
			}
			// start 不得拉起新的控制器：数据目录保持原样（实例锁、状态文件、注册表都不应出现）。
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Errorf("数据目录被改动: %v, %v", entries, err)
			}
		})
	}
}

// 离线清理拿不到实例锁时要区分两种情况：锁一直被占用，或者根本打不开锁文件（把原因说出来）。
func TestCleanupReportsWhyTheInstanceLockIsUnavailable(t *testing.T) {
	configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
	cleaned := stubCleanup(t)

	t.Run("held", func(t *testing.T) {
		dir := t.TempDir()
		holdInstanceLock(t, dir)
		var code int
		_, stderr := captureOutput(t, func() { code = runCleanupLocked(configFile, dir) })
		requireOutput(t, "cleanup", code, ExitError, stderr, "控制器仍在运行或无法获取实例锁")
	})
	t.Run("cannot open", func(t *testing.T) {
		// 数据目录不存在：锁文件无法创建，与无权打开属于同一类错误（不是等待超时）。
		dir := filepath.Join(t.TempDir(), "missing", "data")
		var code int
		started := time.Now()
		_, stderr := captureOutput(t, func() { code = runCleanupLocked(configFile, dir) })
		requireOutput(t, "cleanup", code, ExitError, stderr, "错误：无法获取实例锁:", app.LockFileName)
		if elapsed := time.Since(started); elapsed >= lockSettleTimeout {
			t.Errorf("打不开锁文件不应等满 %s（用了 %s）", lockSettleTimeout, elapsed)
		}
	})
	if *cleaned {
		t.Error("没有拿到实例锁就开始清理")
	}
}
