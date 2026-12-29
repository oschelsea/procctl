package control

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"procctl/internal/app"
	"procctl/internal/service"
	"procctl/model"
)

// holdInstanceLock 占住实例锁，相当于有控制器在运行（但不应答 RPC）。
func holdInstanceLock(t *testing.T, dir string) *flock.Flock {
	t.Helper()
	lock := flock.New(filepath.Join(dir, app.LockFileName))
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatalf("lock: %v %v", locked, err)
	}
	t.Cleanup(func() { _ = lock.Unlock() })
	return lock
}

func writeStatus(t *testing.T, dir string, status app.ControllerStatus) {
	t.Helper()
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, app.StatusFileName), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// 控制器持有实例锁却不应答 RPC：只有明确要求 --force、且能从状态文件确认它的身份时才终止它。
func TestStopUnresponsiveController(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		code     int
		killed   bool
		fragment string
	}
	for name, tc := range map[string]struct {
		exe    string
		force  bool
		status func(pid int, config string) *app.ControllerStatus
		want   outcome
	}{
		"without force": {
			self, false,
			func(pid int, config string) *app.ControllerStatus {
				return &app.ControllerStatus{ControllerPid: pid, State: "RUNNING", ConfigFile: config, UpdatedAt: time.Now()}
			},
			outcome{ExitError, false, "--force"},
		},
		"force": {
			self, true,
			func(pid int, config string) *app.ControllerStatus {
				return &app.ControllerStatus{ControllerPid: pid, State: "RUNNING", ConfigFile: config, UpdatedAt: time.Now()}
			},
			outcome{ExitOK, true, "强制终止"},
		},
		"not procctl": {
			copyExecutable(t), true,
			func(pid int, config string) *app.ControllerStatus {
				return &app.ControllerStatus{ControllerPid: pid, State: "RUNNING", ConfigFile: config, UpdatedAt: time.Now()}
			},
			outcome{ExitError, false, "身份校验失败"},
		},
		// 状态文件写于该进程创建之前：PID 已被另一个 procctl（可能属于其他产品）复用。
		"reused pid": {
			self, true,
			func(pid int, config string) *app.ControllerStatus {
				return &app.ControllerStatus{ControllerPid: pid, State: "RUNNING", ConfigFile: config, UpdatedAt: time.Now().Add(-time.Hour)}
			},
			outcome{ExitError, false, "拒绝强制终止"},
		},
		"already stopped": {
			self, true,
			func(pid int, config string) *app.ControllerStatus {
				return &app.ControllerStatus{ControllerPid: pid, State: "STOPPED", ConfigFile: config, UpdatedAt: time.Now()}
			},
			outcome{ExitError, false, "拒绝强制终止"},
		},
		"no status file": {
			self, true, func(int, string) *app.ControllerStatus { return nil },
			outcome{ExitError, false, "拒绝强制终止"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
			lock := holdInstanceLock(t, dir)
			helper := startHelper(t, tc.exe)
			pid := helper.Process.Pid
			if status := tc.status(pid, configFile); status != nil {
				writeStatus(t, dir, *status)
			}
			// 真正的控制器死后锁随之释放；这里由测试代为释放。
			go func() {
				waitGone(pid)
				_ = lock.Unlock()
			}()
			var code int
			stdout, stderr := captureOutput(t, func() { code = RunStopOperation("processes.yml", false, dir, tc.force) })
			requireOutput(t, "stop", code, tc.want.code, stdout+stderr, tc.want.fragment)
			if alive := model.IsPidAlive(pid); alive == tc.want.killed {
				t.Errorf("controller alive = %v, want killed = %v", alive, tc.want.killed)
			}
			if tc.want.killed { // 未指定配置文件时，按控制器实际使用的那份清理
				requireOutput(t, "stop", code, tc.want.code, stdout, configFile)
			}
		})
	}
}

// restart --force 面对不应答的控制器时，同样终止它，并沿用它原来的配置启动新的控制器。
func TestForcedRestartReplacesUnresponsiveController(t *testing.T) {
	p := newProduct(t)
	p.write(t, "web")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	lock := holdInstanceLock(t, p.dir)
	helper := startHelper(t, self)
	pid := helper.Process.Pid
	writeStatus(t, p.dir, app.ControllerStatus{ControllerPid: pid, State: "RUNNING", ConfigFile: p.config, UpdatedAt: time.Now()})
	go func() {
		waitGone(pid)
		_ = lock.Unlock()
	}()
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunRestartOperation("processes.yml", false, p.dir, false) })
	requireOutput(t, "restart", code, ExitError, stdout+stderr)
	if !model.IsPidAlive(pid) {
		t.Fatal("restart without --force killed the controller")
	}
	stdout, stderr = captureOutput(t, func() { code = RunRestartOperation("processes.yml", false, p.dir, true) })
	requireOutput(t, "restart --force", code, ExitOK, stdout+stderr, "沿用控制器当前使用的配置", p.config, "均已就绪")
	if controller, processes := p.pids(t); controller == pid || processes["web"] <= 0 {
		t.Errorf("controller %d, processes %v", controller, processes)
	}
}
