package control

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/internal/service"
	"procctl/model"
	"procctl/process"
)

// TestMain 让测试二进制能充当真正的后台控制器：RunStartOperation 以
// "<当前可执行文件> --config <配置文件> --daemon" 拉起自己，与 main 对该命令行的处理保持一致。
func TestMain(m *testing.M) {
	if len(os.Args) == 4 && os.Args[1] == "--config" && os.Args[3] == "--daemon" {
		app.SetupLogging()
		dir := app.DataDir()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			os.Exit(1)
		}
		os.Exit(app.RunController(os.Args[2], true, dir))
	}
	lockSettleTimeout = 2 * time.Second
	os.Exit(m.Run())
}

// TestControlHelperProcess 不是测试，而是长驻的辅助子进程；GO_CONTROL_EXIT_FILE 出现后退出。
func TestControlHelperProcess(t *testing.T) {
	if os.Getenv("GO_CONTROL_HELPER") != "1" {
		return
	}
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if path := os.Getenv("GO_CONTROL_EXIT_FILE"); path != "" {
			if _, err := os.Stat(path); err == nil {
				break
			}
		}
	}
	os.Exit(0)
}

// product 是一个产品目录：独立的数据目录、日志目录与配置文件。
type product struct {
	dir, config string
}

func newProduct(t *testing.T) *product {
	t.Helper()
	stubServiceRegistration(t, service.Registration{}, false)
	root := t.TempDir()
	p := &product{dir: filepath.Join(root, "data"), config: filepath.Join(root, "processes.yml")}
	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATA_DIR", p.dir)
	t.Setenv("LOGGING_DIR", filepath.Join(root, "logs"))
	// 兜底：测试中途失败时也不留下后台控制器与受管进程，否则临时目录无法删除。
	t.Cleanup(func() {
		captureOutput(t, func() {
			if runningControllerStatus(p.dir) != nil {
				RunStopOperation(p.config, false, p.dir, true)
			}
		})
	})
	return p
}

// write 写出配置：每个条目为 "名称" 或 "名称@修订"；修订写进环境变量，变化即配置变化。
// 名称以 missing 开头的进程指向不存在的命令。
func (p *product) write(t *testing.T, processes ...string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var builder strings.Builder
	builder.WriteString("version: 2\nprocesses:\n")
	for _, item := range processes {
		name, revision, _ := strings.Cut(item, "@")
		command := exe
		if strings.HasPrefix(name, "missing") {
			command = filepath.Join(p.dir, "no-such-program")
		}
		fmt.Fprintf(&builder, `  - name: %s
    exec:
      command: '%s'
      args: ['-test.run=^TestControlHelperProcess$']
      environment: {GO_CONTROL_HELPER: '1', REVISION: '%s'}
    restart: {policy: never}
    health: {type: disabled}
    shutdown: {timeout: 200ms}
`, name, command, revision)
	}
	if err := os.WriteFile(p.config, []byte(builder.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (p *product) pids(t *testing.T) (controller int, processes map[string]int) {
	t.Helper()
	status := runningControllerStatus(p.dir)
	if status == nil {
		t.Fatal("controller is not running")
	}
	processes = map[string]int{}
	for _, snapshot := range status.Processes {
		processes[snapshot.Name] = snapshot.PID
	}
	return status.ControllerPID, processes
}

func startHelper(t *testing.T, exe string, env ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(exe, "-test.run=^TestControlHelperProcess$")
	cmd.Env = append(append(os.Environ(), "GO_CONTROL_HELPER=1"), env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	return cmd
}

func waitGone(pid int) bool {
	for deadline := time.Now().Add(10 * time.Second); model.IsPidAlive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

func requireOutput(t *testing.T, step string, code, want int, output string, fragments ...string) {
	t.Helper()
	if code != want {
		t.Fatalf("%s: exit code = %d, want %d\n%s", step, code, want, output)
	}
	for _, fragment := range fragments {
		if !strings.Contains(output, fragment) {
			t.Fatalf("%s: output does not contain %q:\n%s", step, fragment, output)
		}
	}
}

// 后台模式从启动到停止的完整流程，全部经由真实的后台进程、实例锁与 RPC。
func TestBackgroundLifecycle(t *testing.T) {
	p := newProduct(t)
	p.write(t, "db", "web@1")
	run := func(step string, want int, operation func() int, fragments ...string) {
		t.Helper()
		var code int
		stdout, stderr := captureOutput(t, func() { code = operation() })
		requireOutput(t, step, code, want, stdout+stderr, fragments...)
	}
	start := func() int { return RunStartOperation(p.config, p.dir) }

	run("status before start", ExitError, func() int { return RunStatusOperation(p.dir) }, "未运行")
	run("start", ExitOK, start, "均已就绪", "db", "web")
	controller, first := p.pids(t)
	if controller == os.Getpid() || first["db"] <= 0 || first["web"] <= 0 {
		t.Fatalf("controller %d, processes %v", controller, first)
	}
	run("start again", ExitOK, start, "控制器已在运行")
	run("status", ExitOK, func() int { return RunStatusOperation(p.dir) }, fmt.Sprintf("PID %d", controller), "RUNNING", p.config)
	run("ctl restart", ExitOK, func() int { return RunProcessOperation(p.dir, "restart", "web") })
	_, second := p.pids(t)
	if second["db"] != first["db"] || second["web"] == first["web"] {
		t.Fatalf("ctl restart: before %v, after %v", first, second)
	}

	// 重载只替换配置有变化的进程；控制器本身不变。
	p.write(t, "db", "web@2", "extra")
	run("reload", ExitOK, func() int { return RunReloadOperation(p.config, false, p.dir) }, "web", "extra")
	sameController, third := p.pids(t)
	if sameController != controller || third["db"] != first["db"] || third["web"] == second["web"] || third["extra"] <= 0 {
		t.Fatalf("reload: before %v, after %v", second, third)
	}

	run("restart", ExitOK, func() int { return RunRestartOperation("processes.yml", false, p.dir, false) }, "沿用控制器当前使用的配置", "均已就绪")
	newController, fourth := p.pids(t)
	if newController == controller || fourth["db"] == first["db"] || !waitGone(controller) {
		t.Fatalf("restart kept old instances: %d %v", newController, fourth)
	}
	run("stop", ExitOK, func() int { return RunStopOperation(p.config, false, p.dir, false) }, "已停止")
	for name, pid := range fourth {
		if model.IsPidAlive(pid) {
			t.Errorf("%s (PID %d) survived stop", name, pid)
		}
	}
	run("status after stop", ExitError, func() int { return RunStatusOperation(p.dir) }, "未运行", "state=STOPPED")
	run("stop again", ExitOK, func() int { return RunStopOperation(p.config, false, p.dir, false) }, "控制器未运行")
}

// 有进程起不来时控制器仍运行，start 用专门的退出码告诉脚本；其余进程不受影响。
func TestStartReportsProcessesThatAreNotReady(t *testing.T) {
	p := newProduct(t)
	p.write(t, "web", "missing-app")
	for _, step := range []string{"start", "start again"} {
		var code int
		stdout, stderr := captureOutput(t, func() { code = RunStartOperation(p.config, p.dir) })
		requireOutput(t, step, code, ExitProcessesNotReady, stderr, "missing-app(FAILED)")
		if !strings.Contains(stdout, "web") || strings.Contains(stderr, "web(") {
			t.Errorf("%s: stdout %q stderr %q", step, stdout, stderr)
		}
	}
}

// 控制器被强杀后，受管进程成为遗留进程：stop 离线清理；直接 start 则先清理再启动新实例。
func TestRecoveryAfterControllerIsKilled(t *testing.T) {
	p := newProduct(t)
	p.write(t, "web")
	crash := func() int {
		t.Helper()
		var code int
		stdout, stderr := captureOutput(t, func() { code = RunStartOperation(p.config, p.dir) })
		requireOutput(t, "start", code, ExitOK, stdout+stderr)
		controller, pids := p.pids(t)
		target, err := os.FindProcess(controller)
		if err != nil {
			t.Fatal(err)
		}
		if err := target.Kill(); err != nil {
			t.Fatal(err)
		}
		if !waitGone(controller) || !model.IsPidAlive(pids["web"]) {
			t.Fatalf("controller %d should be gone and web %d alive", controller, pids["web"])
		}
		return pids["web"]
	}

	leftover := crash()
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation(p.config, false, p.dir, false) })
	requireOutput(t, "stop", code, ExitOK, stdout+stderr, "控制器未运行")
	if !waitGone(leftover) {
		t.Fatal("offline stop left the managed process running")
	}

	leftover = crash()
	stdout, stderr = captureOutput(t, func() { code = RunStartOperation(p.config, p.dir) })
	requireOutput(t, "start after crash", code, ExitOK, stdout+stderr)
	if _, pids := p.pids(t); pids["web"] == leftover || model.IsPidAlive(leftover) {
		t.Fatalf("leftover %d was not replaced: %v", leftover, pids)
	}
}

// 用非默认配置启动的控制器被强制结束后，不带参数的 stop 要按它的配置清理：默认配置可能根本不存在，
// 不能因此报错退出，留下一批无人看管的进程。
func TestStopAfterCrashUsesConfigOfController(t *testing.T) {
	p := newProduct(t)
	defaultConfig := p.config
	p.config = filepath.Join(filepath.Dir(p.config), "custom.yml")
	p.write(t, "web")
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStartOperation(p.config, p.dir) })
	requireOutput(t, "start", code, ExitOK, stdout+stderr)
	controller, pids := p.pids(t)
	target, err := os.FindProcess(controller)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Kill(); err != nil {
		t.Fatal(err)
	}
	if !waitGone(controller) {
		t.Fatalf("controller %d is still running", controller)
	}

	stdout, stderr = captureOutput(t, func() { code = RunStopOperation(defaultConfig, false, p.dir, false) })
	requireOutput(t, "stop", code, ExitOK, stdout+stderr, "控制器未运行", "按上次控制器使用的配置清理: "+p.config)
	if !waitGone(pids["web"]) {
		t.Fatal("the managed process of the killed controller is still running")
	}
}

func TestOfflineCleanupConfig(t *testing.T) {
	dir := t.TempDir()
	existing, custom, missing := filepath.Join(dir, "processes.yml"), filepath.Join(dir, "custom.yml"), filepath.Join(dir, "missing.yml")
	for _, path := range []string{existing, custom} {
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, recorded := offlineCleanupConfig(existing, false, dir); got != existing || recorded {
		t.Errorf("no controller has ever run: %q, %v", got, recorded)
	}
	for name, tc := range map[string]struct {
		cli      string
		explicit bool
		state    string
		config   string
		want     string
	}{
		"crashed":                                  {cli: existing, state: "RUNNING", config: custom, want: custom},
		"killed while stopping":                    {cli: existing, state: "STOPPING", config: custom, want: custom},
		"crashed, no default config":               {cli: missing, state: "RUNNING", config: custom, want: custom},
		"stopped normally":                         {cli: existing, state: "STOPPED", config: custom, want: existing},
		"stopped normally, no default config":      {cli: missing, state: "STOPPED", config: custom, want: custom},
		"config given on the command line":         {cli: existing, explicit: true, state: "RUNNING", config: custom, want: existing},
		"config of the controller no longer there": {cli: existing, state: "RUNNING", config: missing, want: existing},
		"config of the controller is a directory":  {cli: existing, state: "RUNNING", config: dir, want: existing},
		"status without a config":                  {cli: existing, state: "RUNNING", want: existing},
		"same config":                              {cli: custom, state: "RUNNING", config: custom, want: custom},
	} {
		writeStatus(t, dir, app.ControllerStatus{State: tc.state, ConfigFile: tc.config, UpdatedAt: time.Now()})
		got, recorded := offlineCleanupConfig(tc.cli, tc.explicit, dir)
		if got != tc.want || recorded != (tc.want != tc.cli) {
			t.Errorf("%s: %q, %v; want %q", name, got, recorded, tc.want)
		}
	}
}

func TestStartRefusals(t *testing.T) {
	p := newProduct(t)
	expect := func(step string, configFile string, fragments ...string) {
		t.Helper()
		var code int
		stderr := captureStderr(t, func() { code = RunStartOperation(configFile, p.dir) })
		requireOutput(t, step, code, ExitError, stderr, fragments...)
		if runningControllerStatus(p.dir) != nil {
			t.Fatalf("%s: a controller was started", step)
		}
	}
	expect("missing config", p.config, "无效，未启动控制器")
	p.write(t, "web")
	// 实例锁被占但 RPC 不通：后台进程立即退出，错误信息指向日志文件。
	lock := flock.New(filepath.Join(p.dir, app.LockFileName))
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatalf("lock: %v %v", locked, err)
	}
	captureOutput(t, func() { expect("lock held", p.config, "随即退出", app.LogFilePath()) })
	_ = lock.Unlock()
	stubServiceRegistration(t, testRegistration, true)
	expect("service managed", p.config, "procctl-demo", "systemctl start procctl-demo")
}

func TestStopRefusals(t *testing.T) {
	p := newProduct(t)
	expect := func(step string, want int, fragments ...string) {
		t.Helper()
		var code int
		stdout, stderr := captureOutput(t, func() { code = RunStopOperation(p.config, false, p.dir, false) })
		requireOutput(t, step, code, want, stdout+stderr, fragments...)
	}
	expect("no config to clean up with", ExitError, "加载配置失败")
	p.write(t, "web")
	lock := flock.New(filepath.Join(p.dir, app.LockFileName))
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatalf("lock: %v %v", locked, err)
	}
	expect("lock held", ExitError, "没有响应本机 RPC", "--force")
	_ = lock.Unlock()
	expect("nothing running", ExitOK, "控制器未运行")
}

// copyExecutable 复制测试二进制，得到"不是控制器可执行文件"的程序。
func copyExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	name := "other"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	target, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(target, source); err != nil {
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// stop 的强制终止只在 --force 时发生，且只对确认是 procctl 的进程发生。
func TestStopWhenShutdownRequestFails(t *testing.T) {
	stubServiceRegistration(t, service.Registration{}, false)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		exe      string
		force    bool
		code     int
		killed   bool
		fragment string
	}{
		"without force":      {exe, false, ExitError, false, "请求关闭失败"},
		"force":              {exe, true, ExitOK, true, "改为强制终止"},
		"force, not procctl": {copyExecutable(t), true, ExitError, false, "身份校验失败"},
	} {
		t.Run(name, func(t *testing.T) {
			helper := startHelper(t, tc.exe)
			configFile := writeTestConfig(t, "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n")
			dir, _ := startFakeController(t, func(request localrpc.Request) localrpc.Response {
				if request.Method == "status" {
					return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{ControllerPID: helper.Process.Pid, State: "RUNNING", ConfigFile: configFile}}
				}
				return localrpc.Response{Error: "拒绝关闭"}
			})
			var code int
			stdout, stderr := captureOutput(t, func() { code = RunStopOperation("processes.yml", false, dir, tc.force) })
			requireOutput(t, "stop", code, tc.code, stdout+stderr, tc.fragment)
			if tc.killed {
				// 未指定配置文件时按控制器实际使用的配置清理。
				requireOutput(t, "stop", code, tc.code, stdout, configFile)
				if !waitGone(helper.Process.Pid) {
					t.Error("controller survived --force")
				}
			} else if !model.IsPidAlive(helper.Process.Pid) {
				t.Error("process was killed")
			}
		})
	}
}

// 关闭请求被接受后，stop 要等控制器进程真正退出才返回成功。
func TestStopWaitsForControllerExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exitFile := filepath.Join(t.TempDir(), "exit")
	helper := startHelper(t, exe, "GO_CONTROL_EXIT_FILE="+exitFile)
	dir, _ := startFakeController(t, func(request localrpc.Request) localrpc.Response {
		if request.Method == "shutdown" {
			time.AfterFunc(300*time.Millisecond, func() { _ = os.WriteFile(exitFile, nil, 0o644) })
		}
		return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{ControllerPID: helper.Process.Pid, State: "RUNNING"}}
	})
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunStopOperation("processes.yml", false, dir, false) })
	alive := model.IsPidAlive(helper.Process.Pid)
	requireOutput(t, "stop", code, ExitOK, stdout+stderr, "控制器及受管进程已停止")
	if alive {
		t.Error("stop returned while the controller was still running")
	}
}

// 控制器能应答但拒绝查询时，status 要报告失败原因而不是空表。
func TestStatusReportsControllerError(t *testing.T) {
	dir, _ := startFakeController(t, func(localrpc.Request) localrpc.Response { return localrpc.Response{Error: "内部错误"} })
	var code int
	stderr := captureStderr(t, func() { code = RunStatusOperation(dir) })
	requireOutput(t, "status", code, ExitError, stderr, "状态查询失败", "内部错误")
}

func TestStatusTableShowsProcessDetails(t *testing.T) {
	status := &localrpc.StatusPayload{SchemaVersion: 2, ControllerPID: 42, State: "RUNNING", ConfigFile: "a.yml", Processes: []process.ProcessSnapshot{
		{Name: "web", Phase: process.PhaseBackoff, DesiredState: process.DesiredUp, Health: process.HealthUnknown, PID: -1, Generation: 3, RestartCount: 2, LastError: "退出码 1"},
		{Name: "db", Phase: process.PhaseRunning, DesiredState: process.DesiredUp, Health: process.HealthHealthy, PID: 77, Generation: 1},
	}}
	stdout, _ := captureOutput(t, func() { printStatusTable(status) })
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 4 {
		t.Fatalf("table:\n%s", stdout)
	}
	for index, fragments := range [][]string{{"PID 42", "RUNNING", "schema=2"}, {"a.yml"}, {"web", "BACKOFF", "generation=3", "restarts=2", `error="退出码 1"`}, {"db", "HEALTHY", "pid=77"}} {
		for _, fragment := range fragments {
			if !strings.Contains(lines[index], fragment) {
				t.Errorf("line %d lacks %q: %s", index, fragment, lines[index])
			}
		}
	}
	if strings.Contains(lines[3], "error=") {
		t.Errorf("healthy process shows an error: %s", lines[3])
	}
}
