package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"procctl/internal/app"
	"procctl/model"
)

// 端到端用例：构建真实的 procctl 可执行文件，像用户一样通过命令行使用它，只检查退出码、输出与落盘文件。

// e2eExitSuffix 加在 GO_E2E_PIDFILE 之后得到的文件写着“PID 退出码”时，那个实例以该退出码自行结束。
const e2eExitSuffix = ".exit"

func TestE2EHelperProcess(t *testing.T) {
	if os.Getenv("GO_E2E_HELPER") == "1" {
		fmt.Println("managed process output")
		if path := os.Getenv("GO_E2E_PIDFILE"); path != "" { // 每个实例追加一行
			if file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
				_, _ = fmt.Fprintln(file, os.Getpid())
				_ = file.Close()
			}
		}
		if address := os.Getenv("GO_E2E_LISTEN"); address != "" {
			delay, _ := time.ParseDuration(os.Getenv("GO_E2E_DELAY"))
			time.Sleep(delay)
			if _, err := net.Listen("tcp", address); err != nil {
				os.Exit(3)
			}
		}
		for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			var pid, code int
			data, _ := os.ReadFile(os.Getenv("GO_E2E_PIDFILE") + e2eExitSuffix)
			if _, err := fmt.Sscan(string(data), &pid, &code); err == nil && pid == os.Getpid() {
				os.Exit(code)
			}
		}
		os.Exit(0)
	}
}

var (
	buildOnce sync.Once
	binary    string
	buildErr  error
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_SCRIPT_STUB") != "" {
		runScriptStub()
	}
	code := m.Run()
	if binary != "" {
		_ = os.RemoveAll(filepath.Dir(binary))
	}
	os.Exit(code)
}

func buildBinary(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("-short 跳过端到端用例")
	}
	buildOnce.Do(func() {
		var dir string
		if dir, buildErr = os.MkdirTemp("", "procctl-e2e-"); buildErr != nil {
			return
		}
		binary = filepath.Join(dir, "procctl")
		if runtime.GOOS == "windows" {
			binary += ".exe"
		}
		if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("%w\n%s", err, output)
		}
	})
	if errors.Is(buildErr, exec.ErrNotFound) {
		t.Skip("找不到 go 工具链，无法构建可执行文件")
	}
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return binary
}

type e2eProduct struct {
	t   *testing.T
	exe string
	dir string
}

func newE2EProduct(t *testing.T) *e2eProduct {
	p := &e2eProduct{t: t, exe: buildBinary(t), dir: t.TempDir()}
	// 兜底：用例中途失败也不留下后台控制器。没有配置文件或控制器未运行时该命令无副作用。
	t.Cleanup(func() { p.run("", "stop", "--force") })
	return p
}

// command 构造在产品目录中执行 procctl 的命令。使用默认的 data/ 与 logs/ 目录，不受运行测试时的环境影响。
func (p *e2eProduct) command(args ...string) *exec.Cmd {
	cmd := exec.Command(p.exe, args...)
	cmd.Dir = p.dir
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "DATA_DIR=") && !strings.HasPrefix(item, "LOGGING_DIR=") && !strings.HasPrefix(item, "LOG_LEVEL=") {
			cmd.Env = append(cmd.Env, item)
		}
	}
	return cmd
}

// run 在产品目录中执行 procctl，返回退出码与合并后的输出。
func (p *e2eProduct) run(stdin string, args ...string) (int, string) {
	p.t.Helper()
	cmd := p.command(args...)
	cmd.Stdin = strings.NewReader(stdin)
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		p.t.Fatalf("procctl %v: %v", args, err)
	}
	return cmd.ProcessState.ExitCode(), string(output)
}

func (p *e2eProduct) expect(code int, args []string, fragments ...string) string {
	p.t.Helper()
	got, output := p.run("", args...)
	if got != code {
		p.t.Fatalf("procctl %v: exit code = %d, want %d\n%s", args, got, code, output)
	}
	for _, fragment := range fragments {
		if !strings.Contains(output, fragment) {
			p.t.Fatalf("procctl %v: output lacks %q:\n%s", args, fragment, output)
		}
	}
	return output
}

func (p *e2eProduct) write(name, content string) {
	p.t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(content), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *e2eProduct) helperConfig(names ...string) string {
	p.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		p.t.Fatal(err)
	}
	var builder strings.Builder
	builder.WriteString("version: 2\nprocesses:\n")
	for _, name := range names {
		command := exe
		if name == "missing" {
			command = "./no-such-program"
		}
		fmt.Fprintf(&builder, `  - name: %s
    exec: {command: '%s', args: ['-test.run=^TestE2EHelperProcess$'], environment: {GO_E2E_HELPER: '1'}}
    output: {redirect: true, stdoutFile: logs/%s.log}
    restart: {policy: never}
    health: {type: disabled}
    shutdown: {timeout: 200ms}
`, name, command, name)
	}
	return builder.String()
}

func (p *e2eProduct) status() app.ControllerStatus {
	p.t.Helper()
	data, err := os.ReadFile(filepath.Join(p.dir, "data", app.StatusFileName))
	if err != nil {
		p.t.Fatal(err)
	}
	var status app.ControllerStatus
	if err := json.Unmarshal(data, &status); err != nil {
		p.t.Fatal(err)
	}
	return status
}

// 退出码是脚本依赖的契约：用法错误 2，运行失败 1，帮助与版本 0。
func TestE2EExitCodes(t *testing.T) {
	p := newE2EProduct(t)
	p.expect(0, []string{"--version"}, "procctl "+version)
	p.expect(0, []string{"--help"}, "用法")
	for _, args := range [][]string{{"--bogus"}, {"start", "stop"}, {"ctl"}, {"ctl", "restart"}, {"--config"}, {"start", "--workdir", p.dir}} {
		p.expect(2, args, "错误", "用法")
	}
	if entries, err := os.ReadDir(p.dir); err != nil || len(entries) != 0 {
		t.Fatalf("usage errors must not touch the product directory: %v %v", entries, err)
	}
	p.expect(1, []string{"status"}, "未运行")
	p.expect(1, []string{"ctl", "status"})
	p.expect(1, []string{"reload"})
	p.expect(1, []string{"start"}, "processes.yml", "无效")
	p.expect(1, []string{"--daemon"}, "启动进程控制器失败")
	p.expect(1, []string{"install"}, "processes.yml")
	p.expect(2, []string{"uninstall", p.dir}, "--workdir")
	// 登记其他目录的产品时，默认配置也在那个目录里找。
	other := filepath.Join(p.dir, "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	p.expect(1, []string{"install", "--workdir", other}, filepath.Join("other", "processes.yml"))
	p.expect(1, []string{"--service", "--workdir", filepath.Join(p.dir, "missing")}, "切换工作目录失败")
}

func TestE2EBackgroundLifecycle(t *testing.T) {
	p := newE2EProduct(t)
	// 只有 config.yml 时作为默认配置。
	p.write("config.yml", p.helperConfig("db", "web"))
	p.expect(0, []string{"start"}, "均已就绪", "config.yml")
	// 执行两次：重复停止是幂等的。
	p.expect(0, []string{"ctl", "stop", "web"})
	p.expect(0, []string{"ctl", "stop", "web"})
	p.expect(0, []string{"ctl", "status", "web"}, "STOPPED")
	p.expect(1, []string{"ctl", "start", "ghost"}, "ghost")
	p.expect(0, []string{"ctl", "start", "web"})
	p.expect(0, []string{"status"}, "RUNNING", "db", "web")
	p.write("config.yml", p.helperConfig("db"))
	p.expect(0, []string{"reload"}, "web")
	if output := p.expect(0, []string{"status"}, "db"); strings.Contains(output, "web") {
		t.Errorf("removed process is still listed:\n%s", output)
	}
	p.expect(0, []string{"restart"}, "均已就绪")
	p.expect(0, []string{"ctl", "stop-all"}, "已停止全部受管进程")
	p.expect(0, []string{"stop"}, "已停止")
	if status := p.status(); status.State != "STOPPED" || status.Processes[0].PID > 0 {
		t.Errorf("status.json after stop: %+v", status)
	}
	// 受管进程的输出按产品目录解析并保留，重启后追加。
	if data, err := os.ReadFile(filepath.Join(p.dir, "logs", "db.log")); err != nil || strings.Count(string(data), "managed process output") != 2 {
		t.Errorf("db.log = %q, %v", data, err)
	}
	if data, err := os.ReadFile(filepath.Join(p.dir, "logs", "procctl.log")); err != nil || !strings.Contains(string(data), "level=INFO") {
		t.Errorf("procctl.log is missing or empty: %v", err)
	}
}

func TestE2EStartWithFailingProcess(t *testing.T) {
	p := newE2EProduct(t)
	p.write("processes.yml", p.helperConfig("web", "missing"))
	p.expect(3, []string{"start"}, "missing(FAILED)")
	p.expect(0, []string{"stop"})

	// 命令不存在但允许重启：单独启动时照样返回 1 并说明原因，控制器随后按策略重试。
	retrying := strings.Replace(p.helperConfig("missing"), "policy: never", "policy: on-failure, initialDelay: 5m", 1)
	p.write("processes.yml", p.helperConfig("web")+strings.TrimPrefix(retrying, "version: 2\nprocesses:\n")+"    autoStart: false\n")
	p.expect(0, []string{"start"}, "均已就绪")
	p.expect(1, []string{"ctl", "start", "missing"}, "no-such-program", "自动重试")
	p.expect(1, []string{"ctl", "restart", "missing"}, "no-such-program", "自动重试")
	p.expect(0, []string{"ctl", "status", "missing"}, "BACKOFF")
	p.expect(0, []string{"stop"})
}

// 控制器被强行结束后，下一次 start 终止遗留实例并恢复服务。
func TestE2ERecoversFromControllerCrash(t *testing.T) {
	p := newE2EProduct(t)
	p.write("processes.yml", p.helperConfig("web"))
	p.expect(0, []string{"start"})
	match := regexp.MustCompile(`(?s)PID (\d+),.* pid=(\d+)`).FindStringSubmatch(p.expect(0, []string{"status"}))
	if match == nil {
		t.Fatal("status does not show the controller and process PIDs")
	}
	controllerPid, _ := strconv.Atoi(match[1])
	leftover, _ := strconv.Atoi(match[2])
	controller, err := os.FindProcess(controllerPid)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); model.IsPidAlive(controllerPid) && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if !model.IsPidAlive(leftover) {
		t.Fatal("test setup: the managed process should outlive its controller")
	}
	p.expect(1, []string{"status"}, "未运行", "最后监控快照")
	p.expect(0, []string{"start"}, "均已就绪")
	if model.IsPidAlive(leftover) {
		t.Error("leftover instance is still running")
	}
	p.expect(0, []string{"stop"})
}

func TestE2EInteractiveMode(t *testing.T) {
	p := newE2EProduct(t)
	p.write("custom.yml", p.helperConfig("web"))
	code, output := p.run("status\nstop web\nexit\n", "custom.yml")
	if code != 0 || !strings.Contains(output, "web") || !strings.Contains(output, "RUNNING") {
		t.Fatalf("exit code %d:\n%s", code, output)
	}
	if status := p.status(); status.State != "STOPPED" || !strings.HasSuffix(status.ConfigFile, "custom.yml") {
		t.Errorf("status = %+v", status)
	}
}

// 配置文件恰好与某个操作同名：用 --config 指定后，拉起的后台控制器也要把它当作配置文件。
func TestE2EConfigFileNamedLikeAnOperation(t *testing.T) {
	p := newE2EProduct(t)
	p.write("start", p.helperConfig("web"))
	p.expect(0, []string{"start", "--config", "start"}, "均已就绪", "web")
	p.expect(0, []string{"restart"}, "均已就绪")
	p.expect(0, []string{"stop"}, "已停止")
}

// 前台交互模式：控制器不提供 RPC。stop 要如实说明它还在运行；--force 则终止它并清理受管进程。
func TestE2EStopInteractiveController(t *testing.T) {
	p := newE2EProduct(t)
	p.write("processes.yml", p.helperConfig("web"))
	cmd := p.command()
	input, err := cmd.StdinPipe() // 保持打开：交互 Shell 一直等待输入
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill(); <-exited })

	managed := 0
	for deadline := time.Now().Add(30 * time.Second); managed == 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the managed process was not reported in status.json")
		}
		if status := app.ReadControllerStatus(filepath.Join(p.dir, "data")); status != nil && status.ControllerPid == cmd.Process.Pid {
			for _, process := range status.Processes {
				managed = max(managed, process.PID)
			}
		}
	}
	p.expect(1, []string{"stop"}, "没有响应本机 RPC", "--force")
	if !model.IsPidAlive(cmd.Process.Pid) || !model.IsPidAlive(managed) {
		t.Fatal("stop without --force terminated something")
	}
	p.expect(0, []string{"stop", "--force"}, "强制终止")
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the controller survived stop --force")
	}
	if model.IsPidAlive(managed) {
		t.Errorf("managed process %d survived stop --force", managed)
	}
}
