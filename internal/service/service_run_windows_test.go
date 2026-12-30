//go:build windows

package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"

	"procctl/internal/app"
	"procctl/model"
	"procctl/process"
)

// 本文件不向服务管理器登记任何服务：生命周期回调用通道驱动，安装只覆盖登记之前的检查。

func TestServiceHelperProcess(t *testing.T) {
	if os.Getenv("GO_SERVICE_HELPER") == "1" {
		time.Sleep(5 * time.Minute)
		os.Exit(0)
	}
}

func writeServiceConfig(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "processes.yml")
	content := fmt.Sprintf(`version: 2
processes:
  - name: web
    exec: {command: '%s', args: ['-test.run=^TestServiceHelperProcess$'], environment: {GO_SERVICE_HELPER: '1'}}
    restart: {policy: never}
    health: {type: disabled}
    shutdown: {timeout: 200ms}
`, exe)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func nextStatus(t *testing.T, statuses <-chan svc.Status) svc.Status {
	t.Helper()
	select {
	case status := <-statuses:
		return status
	case <-time.After(20 * time.Second):
		t.Fatal("the service did not report a status")
		return svc.Status{}
	}
}

// SCM 停止、关机以及 procctl stop（RPC）都要走同一条优雅关闭路径：先报告 StopPending，停完受管进程再返回 0。
func TestServiceHandlerLifecycle(t *testing.T) {
	for name, stop := range map[string]func(*app.ControllerRuntime, chan<- svc.ChangeRequest){
		"scm stop":        func(_ *app.ControllerRuntime, r chan<- svc.ChangeRequest) { r <- svc.ChangeRequest{Cmd: svc.Stop} },
		"system shutdown": func(_ *app.ControllerRuntime, r chan<- svc.ChangeRequest) { r <- svc.ChangeRequest{Cmd: svc.Shutdown} },
		"pre-shutdown": func(_ *app.ControllerRuntime, r chan<- svc.ChangeRequest) {
			r <- svc.ChangeRequest{Cmd: svc.PreShutdown}
		},
		"procctl stop": func(rt *app.ControllerRuntime, _ chan<- svc.ChangeRequest) { rt.RequestShutdown("RPC") },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			configFile := writeServiceConfig(t, dir)
			ready := make(chan *app.ControllerRuntime, 1)
			initialize := func() (*app.ControllerRuntime, error) {
				rt, err := initializeServiceRuntime(configFile, dir)
				if err == nil {
					t.Cleanup(rt.DoShutdown)
					ready <- rt
				}
				return rt, err
			}
			requests, statuses := make(chan svc.ChangeRequest), make(chan svc.Status, 16)
			type result struct {
				specific bool
				code     uint32
			}
			done := make(chan result, 1)
			go func() {
				specific, code := (&procctlServiceHandler{initialize: initialize}).Execute(nil, requests, statuses)
				done <- result{specific, code}
			}()
			if got := nextStatus(t, statuses); got.State != svc.StartPending {
				t.Fatalf("first status = %+v", got)
			}
			if got := nextStatus(t, statuses); got.State != svc.Running || got.Accepts != svc.AcceptStop|svc.AcceptShutdown|svc.AcceptPreShutdown {
				t.Fatalf("second status = %+v", got)
			}
			// 查询与未支持的控制码都要原样回报当前状态，不能影响运行。
			for _, command := range []svc.Cmd{svc.Interrogate, svc.Pause} {
				current := svc.Status{State: svc.Running, CheckPoint: 7}
				requests <- svc.ChangeRequest{Cmd: command, CurrentStatus: current}
				if got := nextStatus(t, statuses); got != current {
					t.Fatalf("command %d: status = %+v", command, got)
				}
			}
			pid := waitManagedPid(t, dir)
			stop(<-ready, requests)
			if got := nextStatus(t, statuses); got.State != svc.StopPending || got.WaitHint == 0 || got.CheckPoint == 0 {
				t.Fatalf("status while stopping = %+v", got)
			}
			select {
			case got := <-done:
				if got.specific || got.code != 0 {
					t.Errorf("Execute = %+v, want a clean exit", got)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the service did not stop")
			}
			if model.IsPidAlive(pid) {
				t.Errorf("managed process %d survived the service", pid)
			}
			if st := app.ReadControllerStatus(dir); st == nil || st.State != "STOPPED" {
				t.Errorf("final status = %+v", st)
			}
		})
	}
}

// waitManagedPid 从 PID 注册表读取受管进程的 PID；服务异步启动受管进程，需要等待登记出现。
func waitManagedPid(t *testing.T, dir string) int {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if record, ok := process.NewPidRegistry(filepath.Join(dir, app.PidRegistryFileName)).Get("web"); ok && record.Pid > 0 {
			return record.Pid
		}
	}
	t.Fatal("the service did not start its processes")
	return 0
}

// 服务进程起不来时必须以非零码退出，让服务管理器执行恢复策略；失败后不留下锁与受管进程。
func TestRunServiceFailures(t *testing.T) {
	ignored := filepath.Join(t.TempDir(), "DATA_DIR")
	t.Setenv("DATA_DIR", ignored) // 服务固定使用产品目录下的 data
	broken := filepath.Join(t.TempDir(), "broken.yml")
	if err := os.WriteFile(broken, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	product := t.TempDir()
	if code := RunService(broken, product); code != 1 {
		t.Errorf("broken config: %d", code)
	}
	if _, err := os.Stat(filepath.Join(product, "data")); err != nil {
		t.Errorf("data directory: %v", err)
	}
	if _, err := os.Stat(ignored); err == nil {
		t.Error("DATA_DIR was used in service mode")
	}
	if code := RunService(broken, blocked); code != 1 {
		t.Errorf("data directory cannot be created: %d", code)
	}

	dir := t.TempDir()
	configFile := writeServiceConfig(t, dir)
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lock := flock.New(filepath.Join(dataDir, app.LockFileName))
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatalf("lock: %v %v", locked, err)
	}
	if code := RunService(configFile, dir); code != 1 {
		t.Errorf("instance already running: %d", code)
	}
	_ = lock.Unlock()
	// 不是由服务管理器启动的：svc.Run 报错，退出码非零。
	if code := RunService(configFile, dir); code != 1 {
		t.Errorf("outside the service manager: %d", code)
	}
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Errorf("instance lock is still held: %v %v", locked, err)
	}
	_ = lock.Unlock()
	if records := process.NewPidRegistry(filepath.Join(dataDir, app.PidRegistryFileName)).All(); len(records) != 0 {
		t.Errorf("processes left behind: %+v", records)
	}
}

// 初始化可能很久：清理上次遗留的进程要等到它们的 shutdown.timeout。期间必须持续上报进度，
// 否则服务管理器会认为服务没有响应；完成之前也不能报告 Running。
func TestServiceReportsProgressWhileInitializing(t *testing.T) {
	previous := serviceHeartbeatInterval
	serviceHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { serviceHeartbeatInterval = previous })

	release := make(chan struct{})
	handler := &procctlServiceHandler{initialize: func() (*app.ControllerRuntime, error) {
		<-release
		return nil, errors.New("初始化失败")
	}}
	requests, statuses := make(chan svc.ChangeRequest), make(chan svc.Status, 16)
	type result struct {
		specific bool
		code     uint32
	}
	done := make(chan result, 1)
	go func() {
		specific, code := handler.Execute(nil, requests, statuses)
		done <- result{specific, code}
	}()
	var last uint32
	for range 4 {
		got := nextStatus(t, statuses)
		if got.State != svc.StartPending || got.CheckPoint <= last || got.WaitHint == 0 || got.Accepts != 0 {
			t.Fatalf("status while initializing = %+v after checkpoint %d", got, last)
		}
		last = got.CheckPoint
	}
	requests <- svc.ChangeRequest{Cmd: svc.Interrogate}
	close(release)
	select {
	case got := <-done:
		// 非零退出码让服务管理器执行恢复策略。
		if !got.specific || got.code == 0 {
			t.Errorf("Execute = %+v, want a failure", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the service did not give up after initialization failed")
	}
	for len(statuses) > 0 {
		if got := <-statuses; got.State != svc.StartPending {
			t.Errorf("a service that failed to initialize reported %+v", got)
		}
	}
	if handler.err == nil {
		t.Error("the initialization error was lost")
	}
}

// 初始化的每一步失败都要释放已占用的资源，恢复策略随后拉起的新进程才能成功。
func TestInitializeServiceRuntimeFailures(t *testing.T) {
	dir := t.TempDir()
	broken := filepath.Join(t.TempDir(), "broken.yml")
	if err := os.WriteFile(broken, []byte("version: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rt, err := initializeServiceRuntime(broken, dir); err == nil || rt != nil {
		t.Fatalf("broken config: %v, %v", rt, err)
	}
	configFile := writeServiceConfig(t, dir)
	first, err := initializeServiceRuntime(configFile, dir)
	if err != nil {
		t.Fatal(err)
	}
	// RPC 端点被占用：第二个实例失败，且不影响第一个。
	if rt, err := initializeServiceRuntime(configFile, dir); err == nil || rt != nil {
		t.Fatalf("occupied RPC endpoint: %v, %v", rt, err)
	}
	first.DoShutdown()
	again, err := initializeServiceRuntime(configFile, dir)
	if err != nil {
		t.Fatalf("after the endpoint is released: %v", err)
	}
	again.DoShutdown()
}

func captureServiceStderr(t *testing.T, fn func()) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stderr")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = file
	fn()
	os.Stderr = previous
	_ = file.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// 产品目录或配置文件无效时，在联系服务管理器之前就拒绝安装。
func TestInstallRejectsInvalidPaths(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	file := writeServiceConfig(t, dir)
	for name, tc := range map[string]struct{ config, workdir, want string }{
		"missing directory": {file, missing, "产品目录不存在"}, "directory is a file": {file, file, "产品目录不存在"},
		"missing config": {missing, dir, "配置文件不存在"}, "config is a directory": {dir, dir, "配置文件不存在"},
	} {
		var code int
		stderr := captureServiceStderr(t, func() { code = RunInstallOperation(tc.config, tc.workdir) })
		if code != 1 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s: code %d, stderr %q", name, code, stderr)
		}
	}
}

// fakeService 按顺序返回预设的停止请求结果与状态，用完后重复最后一项。
type fakeService struct {
	controls []error
	states   []svc.State
	queryErr error
	stops    int
}

func (s *fakeService) Control(cmd svc.Cmd) (svc.Status, error) {
	if cmd != svc.Stop {
		return svc.Status{}, fmt.Errorf("unexpected control %d", cmd)
	}
	err := s.controls[min(s.stops, len(s.controls)-1)]
	s.stops++
	return svc.Status{}, err
}

func (s *fakeService) Query() (svc.Status, error) {
	state := s.states[0]
	if len(s.states) > 1 {
		s.states = s.states[1:]
	}
	return svc.Status{State: state}, s.queryErr
}

// 卸载只能在服务确实停止之后删除登记：否则控制器与受管进程仍在运行，却报告为已卸载。
func TestStopServiceBeforeUninstall(t *testing.T) {
	previous := serviceStopPollInterval
	serviceStopPollInterval = time.Millisecond
	t.Cleanup(func() { serviceStopPollInterval = previous })
	busy := windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL
	for name, tc := range map[string]struct {
		service fakeService
		stops   int
		want    string // 为空表示成功
	}{
		"not running":        {fakeService{controls: []error{windows.ERROR_SERVICE_NOT_ACTIVE}, states: []svc.State{svc.Stopped}}, 1, ""},
		"stops gradually":    {fakeService{controls: []error{nil}, states: []svc.State{svc.StopPending, svc.StopPending, svc.Stopped}}, 1, ""},
		"still starting":     {fakeService{controls: []error{busy, busy, nil}, states: []svc.State{svc.StartPending, svc.Running, svc.StopPending, svc.Stopped}}, 3, ""},
		"already stopping":   {fakeService{controls: []error{busy}, states: []svc.State{svc.StopPending, svc.Stopped}}, 2, ""},
		"access denied":      {fakeService{controls: []error{windows.ERROR_ACCESS_DENIED}, states: []svc.State{svc.Running}}, 1, windows.ERROR_ACCESS_DENIED.Error()},
		"state is unknown":   {fakeService{controls: []error{nil}, states: []svc.State{0}, queryErr: windows.ERROR_ACCESS_DENIED}, 1, "查询服务状态失败"},
		"never stops":        {fakeService{controls: []error{nil}, states: []svc.State{svc.StopPending}}, 1, "没有停止"},
		"never accepts stop": {fakeService{controls: []error{busy}, states: []svc.State{svc.StartPending}}, 0, "没有停止"},
	} {
		err := stopService(&tc.service, 50*time.Millisecond)
		if (err == nil) != (tc.want == "") || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
		if tc.stops > 0 && tc.service.stops != tc.stops {
			t.Errorf("%s: stop requested %d times, want %d", name, tc.service.stops, tc.stops)
		}
	}
	// 等待时长与关机等待时间都要覆盖优雅关闭的总预算。
	if uninstallStopTimeout <= app.ShutdownBudget || preshutdownTimeout <= app.ShutdownBudget {
		t.Errorf("uninstall waits %s and pre-shutdown %s, both must exceed %s", uninstallStopTimeout, preshutdownTimeout, app.ShutdownBudget)
	}
}

// 未登记过的目录：无论是否有管理员权限，卸载都以非零码结束。
func TestUninstallOfUnregisteredProduct(t *testing.T) {
	dir := filepath.Join(t.TempDir(), fmt.Sprintf("procctl-unregistered-%d", time.Now().UnixNano()))
	var code int
	captureServiceStderr(t, func() { code = RunUninstallOperation(dir) })
	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
}
