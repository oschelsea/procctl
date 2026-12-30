package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/model"
	"procctl/process"
)

// 本文件按 docs/verification-matrix.md 中的表格逐格执行真实的 procctl：表格既是说明，也是这里的期望值，两者不会各说各话。

const matrixDocument = "docs/verification-matrix.md"

// matrixTable 读取文档中标记 <!-- matrix:name --> 之后的表格，返回 行名 → 列名 → 单元格。
func matrixTable(t *testing.T, name string) map[string]map[string]string {
	t.Helper()
	data, err := os.ReadFile(matrixDocument)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, found := strings.Cut(strings.ReplaceAll(string(data), "\r\n", "\n"), "<!-- matrix:"+name+" -->\n")
	if !found {
		t.Fatalf("%s 中没有表格 %s", matrixDocument, name)
	}
	split := func(line string) []string {
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for index := range cells {
			cells[index] = strings.TrimSpace(strings.ReplaceAll(cells[index], "`", ""))
		}
		return cells
	}
	var columns []string
	table := map[string]map[string]string{}
	for _, line := range strings.Split(strings.TrimLeft(rest, "\n"), "\n") {
		if !strings.HasPrefix(line, "|") {
			break
		}
		cells := split(line)
		switch {
		case columns == nil:
			columns = cells
		case strings.HasPrefix(cells[0], "-"):
		case len(cells) != len(columns):
			t.Fatalf("%s: 列数不一致: %s", name, line)
		default:
			row := map[string]string{}
			for index := 1; index < len(cells); index++ {
				row[columns[index]] = cells[index]
			}
			table[cells[0]] = row
		}
	}
	if len(table) == 0 {
		t.Fatalf("%s: 表格是空的", name)
	}
	return table
}

// matrixArguments 把列名变成命令行参数；对单个进程操作的命令作用于 web。
func matrixArguments(column string) []string {
	args := strings.Fields(column)
	if len(args) == 2 && args[0] == "ctl" && args[1] != "status" && args[1] != "stop-all" {
		args = append(args, "web")
	}
	return args
}

// 文档引用的测试必须存在：改名或删除测试后，矩阵不能继续声称那一格有它保护。
func TestMatrixDocumentCitesExistingTests(t *testing.T) {
	document, err := os.ReadFile(matrixDocument)
	if err != nil {
		t.Fatal(err)
	}
	existing := map[string]bool{}
	declaration := regexp.MustCompile(`(?m)^func ((?:Test|Fuzz)\w+)\(`)
	err = filepath.WalkDir(".", func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		for _, match := range declaration.FindAllStringSubmatch(string(source), -1) {
			existing[match[1]] = true
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	cited := regexp.MustCompile("`((?:Test|Fuzz)[A-Z]\\w+)`").FindAllStringSubmatch(string(document), -1)
	if len(cited) == 0 {
		t.Fatal("文档没有引用任何测试")
	}
	for _, match := range cited {
		if !existing[match[1]] {
			t.Errorf("文档引用的测试不存在: %s", match[1])
		}
	}
}

// matrixProduct 是矩阵中一格所用的产品：控制器处于某种状态，以及执行命令之前各进程的 PID（没有时为 0）。
type matrixProduct struct {
	*e2eProduct
	controller, managed int
	shutdownCommand     int // 正在执行的 shutdown.command，仅“关闭中”有
}

const matrixPlain = "    health: {type: disabled}\n    shutdown: {timeout: 200ms}\n"

// matrixConfig 返回只有进程 web 的配置；extra 是进程条目内缩进 4 个空格的 YAML，delay 是 web 开始监听 address 之前的等待。
func (p *matrixProduct) matrixConfig(address, delay, extra string) string {
	return fmt.Sprintf(`version: 2
processes:
  - name: web
    exec: {command: '%s', args: ['-test.run=^TestE2EHelperProcess$'], environment: {GO_E2E_HELPER: '1', GO_E2E_LISTEN: '%s', GO_E2E_DELAY: '%s'}}
    restart: {policy: never}
%s`, testExecutable(p.t), address, delay, extra)
}

// hangingShutdown 返回关闭命令长驻不退的配置：停止要用满 timeout。
func (p *matrixProduct) hangingShutdown(timeout time.Duration) string {
	return p.matrixConfig("", "", fmt.Sprintf(
		"    health: {type: disabled}\n    shutdown: {command: '%s', args: ['-test.run=^TestE2EHelperProcess$'], timeout: %s}\n", testExecutable(p.t), timeout))
}

func testExecutable(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

// launch 在前台启动控制器，不等它退出。标准输入保持打开，交互 Shell 会一直等待输入。
func (p *matrixProduct) launch(args ...string) {
	p.t.Helper()
	cmd := p.command(args...)
	input, err := cmd.StdinPipe()
	if err != nil {
		p.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	p.t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill(); <-exited })
}

// await 等到 status.json 显示控制器处于 state 且 web 已有实例，并记下两者的 PID。
func (p *matrixProduct) await(state string) {
	p.t.Helper()
	p.eventually("the controller to reach "+state, func() bool {
		status := app.ReadControllerStatus(filepath.Join(p.dir, "data"))
		if status == nil || status.State != state || len(status.Processes) != 1 || status.Processes[0].PID <= 0 {
			return false
		}
		p.controller, p.managed = status.ControllerPid, status.Processes[0].PID
		return true
	})
}

// awaitShutdownCommand 等到 shutdown.command 开始执行，并记下它的 PID。
func (p *matrixProduct) awaitShutdownCommand() {
	p.t.Helper()
	p.eventually("shutdown.command to start", func() bool {
		for _, record := range process.NewPidRegistry(filepath.Join(p.dir, "data", app.PidRegistryFileName)).All() {
			if record.ShutdownCommand {
				p.shutdownCommand = record.Pid
				return true
			}
		}
		return false
	})
}

// reportedPIDs 返回以 GO_E2E_PIDFILE 启动的进程至今写下的全部 PID，按启动先后排列。
func reportedPIDs(path string) []int {
	data, _ := os.ReadFile(path)
	var pids []int
	for _, line := range strings.Fields(string(data)) {
		if pid, err := strconv.Atoi(line); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (p *e2eProduct) eventually(what string, condition func() bool) {
	p.t.Helper()
	for deadline := time.Now().Add(40 * time.Second); !condition(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// matrixStates 把产品带到矩阵各行所说的状态。
var matrixStates = map[string]func(p *matrixProduct){
	"从未运行": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
	},
	"已停止": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
		p.expect(0, []string{"start"})
		p.expect(0, []string{"stop"})
	},
	"崩溃后": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
		p.expect(0, []string{"start"})
		p.await("RUNNING")
		killAndWait(p.t, p.controller)
		p.controller = 0
	},
	"交互": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
		p.launch()
		p.await("RUNNING")
	},
	"前台守护": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
		p.launch("--daemon")
		p.await("RUNNING")
	},
	"后台": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
		p.expect(0, []string{"start"})
		p.await("RUNNING")
	},
	"启动中": func(p *matrixProduct) {
		address := freeAddress(p.t)
		p.write("processes.yml", p.matrixConfig(address, "5s",
			"    health: {type: tcp, address: '"+address+"', interval: 200ms, failureThreshold: 1000}\n    shutdown: {timeout: 200ms}\n"))
		p.launch("--daemon")
		p.await("STARTING")
	},
	"关闭中": func(p *matrixProduct) {
		p.write("processes.yml", p.hangingShutdown(7*time.Second))
		p.expect(0, []string{"start"})
		p.await("RUNNING")
		stop := p.command("stop")
		if err := stop.Start(); err != nil {
			p.t.Fatal(err)
		}
		p.t.Cleanup(func() { _ = stop.Wait() })
		p.await("STOPPING")
		p.awaitShutdownCommand()
	},
	"失去响应": func(p *matrixProduct) {
		p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
		p.expect(0, []string{"start"})
		p.await("RUNNING")
		if err := suspendProcess(p.controller); err != nil {
			p.t.Fatal(err)
		}
	},
}

func killAndWait(t *testing.T, pid int) {
	t.Helper()
	target, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := target.Kill(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); model.IsPidAlive(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d survived", pid)
		}
	}
}

// fate 比较执行命令前后的 PID：- 前后都没有，+ 新启动，= 仍是原来那个，× 已结束，↻ 换成了新的，! 旧的还在又多出一个。
func fate(before, after int) string {
	alive := before > 0 && model.IsPidAlive(before)
	started := after > 0 && after != before && model.IsPidAlive(after)
	switch {
	case alive && started:
		return "!"
	case alive:
		return "="
	case started && before > 0:
		return "↻"
	case started:
		return "+"
	case before > 0:
		return "×"
	default:
		return "-"
	}
}

// currentPIDs 向当前的控制器查询它和 web 的 PID；得不到应答时返回 0。
func (p *matrixProduct) currentPIDs() (controller, managed int) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	response, err := localrpc.Call(ctx, filepath.Join(p.dir, "data"), localrpc.Request{Method: "status"})
	if err != nil || response.Status == nil {
		return 0, 0
	}
	for _, snapshot := range response.Status.Processes {
		managed = max(snapshot.PID, 0)
	}
	return response.Status.ControllerPID, managed
}

// check 执行一格的命令，核对“退出码 控制器 受管进程”与 want 一致，以及对每一格都成立的要求。
func (p *matrixProduct) check(cmd *exec.Cmd, want string) {
	p.t.Helper()
	begin := time.Now()
	output, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		p.t.Fatal(err)
	}
	elapsed := time.Since(begin)
	controller, managed := p.currentPIDs()
	got := fmt.Sprintf("%d %s %s", cmd.ProcessState.ExitCode(), fate(p.controller, controller), fate(p.managed, managed))
	if got != want {
		p.t.Errorf("got %q, want %q\n%s", got, want, output)
	}
	// 控制器还在运行时说“未运行”，会让人再去启动一个。
	if p.controller > 0 && model.IsPidAlive(p.controller) && strings.Contains(string(output), "未运行") {
		p.t.Errorf("控制器仍在运行，却报告未运行:\n%s", output)
	}
	// 控制器没有执行完的关闭命令不能留下来：它可能把关闭请求发给新启动的实例。
	if p.shutdownCommand > 0 && !model.IsPidAlive(p.controller) && model.IsPidAlive(p.shutdownCommand) {
		p.t.Errorf("控制器已退出，shutdown.command（PID %d）仍在运行\n%s", p.shutdownCommand, output)
	}
	// 没有一格需要等满逐进程操作的时限（2 分钟以上）。时限放得很宽，只为发现这一类问题。
	if elapsed > time.Minute {
		p.t.Errorf("took %s\n%s", elapsed, output)
	}
}

// 外部命令 × 控制器状态。
func TestE2ECommandMatrix(t *testing.T) {
	buildBinary(t)
	table := matrixTable(t, "commands")
	for state, prepare := range matrixStates {
		row, ok := table[state]
		if !ok {
			t.Errorf("文档中没有状态 %s", state)
			continue
		}
		delete(table, state)
		for column, want := range row {
			t.Run(state+"/"+column, func(t *testing.T) {
				t.Parallel()
				p := &matrixProduct{e2eProduct: newE2EProduct(t)}
				prepare(p)
				p.check(p.command(matrixArguments(column)...), want)
			})
		}
	}
	for state := range table {
		t.Errorf("文档中的状态 %s 没有对应的准备步骤", state)
	}
}

// 两条命令同时执行：先后顺序不定，但结束后最多只有一个控制器，也没有无人看管的受管进程。
func TestE2EConcurrentCommands(t *testing.T) {
	buildBinary(t)
	commands := []string{"start", "stop", "stop --force", "restart", "restart --force", "reload", "ctl restart"}
	for index, first := range commands {
		for _, second := range commands[index:] {
			t.Run(first+" + "+second, func(t *testing.T) {
				t.Parallel()
				p := &matrixProduct{e2eProduct: newE2EProduct(t)}
				pidFile := filepath.Join(p.dir, "web.pids")
				p.write("processes.yml", strings.Replace(p.matrixConfig("", "", matrixPlain), "GO_E2E_HELPER: '1'", "GO_E2E_HELPER: '1', GO_E2E_PIDFILE: '"+pidFile+"'", 1))
				p.expect(0, []string{"start"})
				p.await("RUNNING")

				type result struct {
					command string
					code    int
					output  string
				}
				results := make(chan result, 2)
				begin := time.Now()
				for _, command := range []string{first, second} {
					go func() {
						cmd := p.command(matrixArguments(command)...)
						output, _ := cmd.CombinedOutput()
						results <- result{command, cmd.ProcessState.ExitCode(), string(output)}
					}()
				}
				report := ""
				for range 2 {
					r := <-results
					report += fmt.Sprintf("procctl %s: exit %d after %.1fs\n%s\n", r.command, r.code, time.Since(begin).Seconds(), r.output)
				}
				controller, managed := p.currentPIDs()
				if p.controller != controller && model.IsPidAlive(p.controller) {
					t.Errorf("控制器 %d 仍在运行，当前应答的是 %d\n%s", p.controller, controller, report)
				}
				for _, pid := range reportedPIDs(pidFile) {
					if pid != managed && model.IsPidAlive(pid) {
						t.Errorf("受管进程 %d 无人看管，当前控制器管理的是 %d\n%s", pid, managed, report)
					}
				}
				p.expect(0, []string{"stop"})
				for _, pid := range reportedPIDs(pidFile) {
					if model.IsPidAlive(pid) {
						t.Errorf("stop 之后受管进程 %d 仍在运行\n%s", pid, report)
					}
				}
			})
		}
	}
}

// 环境变量 × 运行模式。start 拉起的守护进程要继承执行命令时的环境。
func TestE2EEnvironmentVariables(t *testing.T) {
	buildBinary(t)
	for name, args := range map[string][]string{"后台": {"start"}, "前台守护": {"--daemon"}, "交互": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := &matrixProduct{e2eProduct: newE2EProduct(t)}
			exe := testExecutable(t)
			p.write("processes.yml", fmt.Sprintf(`version: 2
processes:
  - name: web-app
    exec: {command: '%[1]s', args: ['-test.run=^TestE2EHelperProcess$'], environment: {GO_E2E_HELPER: '1'}}
    health: {type: disabled}
  - name: api
    exec: {command: '%[1]s', args: ['-test.run=^TestE2EHelperProcess$'], environment: {GO_E2E_HELPER: '1'}}
    health: {type: disabled}
    shutdown: {timeout: 200ms}
`, exe))
			state, logs := filepath.Join(p.dir, "custom", "state"), filepath.Join("custom", "logs")
			command := func(args ...string) *exec.Cmd {
				cmd := p.command(args...)
				cmd.Env = append(cmd.Env, "DATA_DIR="+state, "LOGGING_DIR="+logs, "LOG_LEVEL=DEBUG", "WEB_APP_ENABLED=0")
				return cmd
			}
			run := func(want int, fragment string, args ...string) {
				t.Helper()
				cmd := command(args...)
				output, _ := cmd.CombinedOutput()
				if code := cmd.ProcessState.ExitCode(); code != want || !strings.Contains(string(output), fragment) {
					t.Fatalf("procctl %v: exit code = %d, want %d and %q\n%s", args, code, want, fragment, output)
				}
			}
			if name == "后台" {
				run(0, "均已就绪", args...)
			} else {
				cmd := command(args...)
				input, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				exited := make(chan struct{})
				go func() { _ = cmd.Wait(); close(exited) }()
				t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill(); <-exited })
			}
			var status *app.ControllerStatus
			p.eventually("the controller to report RUNNING in DATA_DIR", func() bool {
				status = app.ReadControllerStatus(state)
				return status != nil && status.State == "RUNNING"
			})
			t.Cleanup(func() { _ = command("stop", "--force").Run() })
			for _, entry := range status.Processes {
				if entry.Enabled != (entry.Name == "api") || entry.Enabled != model.IsPidAlive(entry.PID) {
					t.Errorf("%s: enabled = %v, pid = %d", entry.Name, entry.Enabled, entry.PID)
				}
			}
			// 其他命令用同样的 DATA_DIR 才能找到它。
			p.expect(1, []string{"status"}, "进程控制器未运行")
			if name == "交互" {
				run(1, "前台交互模式不提供 RPC", "status")
				run(0, "强制终止", "stop", "--force")
			} else {
				run(0, "RUNNING", "status")
				run(0, "已停止", "stop")
			}
			if log, err := os.ReadFile(filepath.Join(p.dir, logs, "procctl.log")); err != nil || !strings.Contains(string(log), "level=DEBUG") {
				t.Errorf("no debug log in LOGGING_DIR: %v", err)
			}
		})
	}
}
