package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

// TestShellHelperProcess 不是真正的测试：作为受管子进程运行时长驻。
func TestShellHelperProcess(t *testing.T) {
	if os.Getenv("GO_CLI_HELPER") == "1" {
		time.Sleep(300 * time.Second)
	}
}

func newShellTestController(t *testing.T, names ...string) *process.Controller {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var specs []config.ProcessSpec
	for _, name := range names {
		specs = append(specs, config.ProcessSpec{
			Name:    name,
			Enabled: true,
			Exec: config.ExecSpec{
				Command:     executable,
				Args:        []string{"-test.run=TestShellHelperProcess"},
				WorkingDir:  t.TempDir(),
				Environment: map[string]string{"GO_CLI_HELPER": "1"},
			},
			Restart: config.RestartSpec{
				Policy: config.RestartNever, InitialDelay: time.Second, MaxDelay: time.Minute, Multiplier: 2,
			},
			Health:   config.HealthSpec{Type: config.HealthDisabled},
			Shutdown: config.ShutdownSpec{Timeout: 100 * time.Millisecond},
		})
	}
	controller, err := process.NewController(specs, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		controller.Shutdown(ctx)
	})
	return controller
}

// runShell 把 input 作为标准输入运行 Shell 直至其返回，得到期间的标准输出。
func runShell(t *testing.T, shell *Shell, input string) string {
	t.Helper()
	inReader, inWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outReader, outWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousIn, previousOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inReader, outWriter
	defer func() { os.Stdin, os.Stdout = previousIn, previousOut }()

	output := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(outReader)
		output <- string(data)
	}()
	go func() {
		_, _ = io.WriteString(inWriter, input)
		_ = inWriter.Close()
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		shell.Run()
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("shell did not return")
	}
	_ = outWriter.Close()
	text := <-output
	_ = outReader.Close()
	_ = inReader.Close()
	return text
}

func requireInOrder(t *testing.T, text string, fragments ...string) {
	t.Helper()
	position := 0
	for _, fragment := range fragments {
		index := strings.Index(text[position:], fragment)
		if index < 0 {
			t.Fatalf("output is missing %q after offset %d:\n%s", fragment, position, text)
		}
		position += index + len(fragment)
	}
}

// 交互模式下对单个进程的启停、重启、查询和全部停止。
func TestShellControlsProcesses(t *testing.T) {
	controller := newShellTestController(t, "api", "worker")
	// stop-all 执行两次：重复停止是幂等的。
	output := runShell(t, NewShell(controller), strings.Join([]string{
		"status", "START api", "status api", "restart api", "stop api", "start worker", "stop-all", "stop-all", "list", "exit", "",
	}, "\n"))
	requireInOrder(t, output,
		"api", "status=STOPPED", "worker", "status=STOPPED",
		"启动 api 成功",
		"status=RUNNING", "desired=UP", "generation=1",
		"重启 api 成功",
		"停止 api 成功",
		"启动 worker 成功",
		"已停止全部受管进程",
		"api", "status=STOPPED", "generation=2", "worker", "status=STOPPED",
	)
	for _, snapshot := range controller.Snapshots() {
		if snapshot.Phase != process.PhaseStopped || snapshot.DesiredState != process.DesiredDown {
			t.Errorf("%s after stop-all: %+v", snapshot.Name, snapshot)
		}
	}
}

func TestShellReportsUsageProblems(t *testing.T) {
	output := runShell(t, NewShell(newShellTestController(t, "api")), strings.Join([]string{
		"", "   ", "help", "bogus", "start", "stop", "restart", "start ghost", "stop ghost", "restart ghost", "status ghost", "reload",
	}, "\n")+"\n")
	requireInOrder(t, output,
		"可用命令", "reload", "exit / quit",
		"未知命令: bogus",
		"启动失败：未指定进程名称", "停止失败：未指定进程名称", "重启失败：未指定进程名称",
		"启动 ghost 失败: 进程不存在", "停止 ghost 失败: 进程不存在", "重启 ghost 失败: 进程不存在",
		"进程不存在: ghost",
		"当前运行方式不支持 reload",
	)
}

// exit/quit 不区分大小写，其后的输入不再执行；标准输入关闭等同于退出。
func TestShellExitCommands(t *testing.T) {
	for _, command := range []string{"exit", "QUIT", "  Exit  "} {
		if output := runShell(t, NewShell(newShellTestController(t, "api")), command+"\nhelp\n"); strings.Contains(output, "可用命令") {
			t.Errorf("%q did not end the shell:\n%s", command, output)
		}
	}
	runShell(t, NewShell(newShellTestController(t, "api")), "")
}

// 对全部进程生效的命令后面多写了内容，多半是想操作某一个进程：指出来，不执行。
func TestShellRejectsArgumentsOfWholeControllerCommands(t *testing.T) {
	controller := newShellTestController(t, "api")
	shell := NewShell(controller)
	shell.SetReloader(func(context.Context) ([]process.ReloadResult, error) {
		t.Error("reload was executed")
		return nil, nil
	})
	requireInOrder(t, runShell(t, shell, "start api\nstop-all api\nreload other.yml\nstatus api\n"),
		"启动 api 成功", "stop-all 不接受参数: api", "reload 不接受参数: other.yml", "status=RUNNING")
}

// 误粘贴的超长文本只是一条无法识别的命令，不能让 Shell（以及控制器和全部进程）退出。
// 没有换行结尾的最后一行同样执行。
func TestShellSurvivesOverlongLine(t *testing.T) {
	output := runShell(t, NewShell(newShellTestController(t, "api")), strings.Repeat("x", 200_000)+"\nstatus api\nstatus ghost")
	requireInOrder(t, output, "未知命令", "status=STOPPED", "进程不存在: ghost")
}

func TestShellReload(t *testing.T) {
	shell := NewShell(newShellTestController(t, "api"))
	calls := 0
	shell.SetReloader(func(ctx context.Context) ([]process.ReloadResult, error) {
		calls++
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("reload must run with a deadline")
		}
		if calls == 1 {
			return nil, errors.New("依赖的进程不存在: ghost")
		}
		return []process.ReloadResult{{Name: "api", Action: process.ReloadChanged, Started: true}}, nil
	})
	requireInOrder(t, runShell(t, shell, "reload\nreload\n"),
		"重载配置失败，未做任何变更: 依赖的进程不存在: ghost",
		"[变更] api", "已按新配置重新启动",
	)
	if calls != 2 {
		t.Fatalf("reloader called %d times, want 2", calls)
	}
}

func TestPrintSnapshotIncludesLastError(t *testing.T) {
	previous := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = writer
	printSnapshot(process.ProcessSnapshot{Name: "db", Phase: process.PhaseBackoff, LastError: "进程退出，退出码 1"})
	printSnapshot(process.ProcessSnapshot{Name: "ok", Phase: process.PhaseRunning})
	os.Stdout = previous
	_ = writer.Close()
	data, _ := io.ReadAll(reader)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `error="进程退出，退出码 1"`) || strings.Contains(lines[1], "error=") {
		t.Fatalf("unexpected output:\n%s", data)
	}
}

// 控制器返回未知的处理方式（例如版本不一致）时也要有可读的输出。
func TestReloadOutcomeUnknownAction(t *testing.T) {
	if got := reloadOutcome(process.ReloadResult{Name: "x", Action: "migrated"}); !strings.Contains(got, "migrated") {
		t.Fatalf("outcome = %q", got)
	}
}

// 没写进程名的 start/stop/restart 立即报告用法问题：不去排队等正在进行的操作（那可能要等上几分钟），
// 查询类命令在此期间同样可用。
func TestShellReportsMissingNameWithoutWaitingForRunningOperation(t *testing.T) {
	controller := newShellTestController(t, "api")
	release := controller.Reserve() // 相当于有一个启停操作正在进行
	defer release()
	started := time.Now()
	output := runShell(t, NewShell(controller), "start\nSTOP\nrestart  \nstatus\nexit\n")
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("shell waited %s for the running operation", elapsed)
	}
	requireInOrder(t, output, "启动失败：未指定进程名称", "停止失败：未指定进程名称", "重启失败：未指定进程名称", "api", "status=STOPPED")
}

// stop-all 没能停下的进程逐个报告，且不得再说“已停止全部受管进程”。
func TestShellStopAllReportsFailures(t *testing.T) {
	controller := newShellTestController(t, "api", "worker")
	shell := NewShell(controller)
	requireInOrder(t, runShell(t, shell, "start api\nstart worker\nexit\n"), "启动 api 成功", "启动 worker 成功")
	// 关闭流程已经开始：stop-all 被它接手，命令本身不能报告成功。
	controller.BeginShutdown()
	output := runShell(t, shell, "stop-all\nstart api\nexit\n")
	requireInOrder(t, output, "停止 ", " 失败: ", "启动 api 失败: ")
	if strings.Contains(output, "已停止全部受管进程") || strings.Contains(output, "成功") {
		t.Errorf("stop-all reported success:\n%s", output)
	}
}
