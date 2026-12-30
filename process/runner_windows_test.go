//go:build windows

package process

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

func TestBuildSpecCommandVisibleConsoleDirectlyExecutesCommand(t *testing.T) {
	spec := config.ProcessSpec{
		Name:        "nacos",
		DisplayName: "云管 Nacos",
		Exec: config.ExecSpec{
			Command:        `D:\MapGIS Cloud\bin\startup.cmd`,
			Args:           []string{"-m", "standalone"},
			VisibleConsole: true,
		},
	}
	want := []string{"cmd", "/d", "/c", "start", "/wait", "云管 Nacos", "cmd", "/d", "/c", "call", `D:\MapGIS Cloud\bin\startup.cmd`, "-m", "standalone", "&", "exit", "/b", "1"}
	if got := buildSpecCommand(spec); !reflect.DeepEqual(got, want) {
		t.Fatalf("命令参数错误：got %#v, want %#v", got, want)
	}
}

func TestConfigureVisibleConsoleCommandLineUsesDisplayName(t *testing.T) {
	spec := config.ProcessSpec{
		Name:        "nacos",
		DisplayName: "云管 Nacos",
		Exec: config.ExecSpec{
			Command:        `D:\MapGIS Cloud\bin\startup.cmd`,
			Args:           []string{"-m", "standalone"},
			VisibleConsole: true,
		},
	}
	cmd := exec.Command("cmd")
	configureVisibleConsoleCommandLine(cmd, spec)
	want := `cmd /d /c start /wait "云管 Nacos" cmd /d /s /c ^"^"D:\MapGIS Cloud\bin\startup.cmd^" -m standalone^" & exit /b 1`
	if got := cmd.SysProcAttr.CmdLine; got != want {
		t.Fatalf("命令行 = %q，want %q", got, want)
	}
	if !strings.Contains(cmd.SysProcAttr.CmdLine, `"云管 Nacos"`) {
		t.Fatal("可见控制台命令行未包含窗口标题")
	}
}

func TestVisibleConsoleSanitizesTitleAndRejectsNewlineArgs(t *testing.T) {
	spec := config.ProcessSpec{
		Name:        "svc",
		DisplayName: "Title\"&%PATH%\r\n",
		Exec: config.ExecSpec{
			Command:        "app.exe",
			Args:           []string{"bad\narg"},
			VisibleConsole: true,
		},
	}
	if got := visibleConsoleTitle(spec); strings.ContainsAny(got, "\"%\r\n") {
		t.Fatalf("visibleConsoleTitle 未过滤危险字符: %q", got)
	}
	if _, err := NewOSProcessRunner().Start(spec, 1); err == nil || !strings.Contains(err.Error(), "参数包含换行符") {
		t.Fatalf("预期拒绝含换行符的可见控制台参数: %v", err)
	}
	spec.Exec.Command, spec.Exec.Args = "app.exe\r\ncalc.exe", nil
	if _, err := NewOSProcessRunner().Start(spec, 1); err == nil || !strings.Contains(err.Error(), "命令包含换行符") {
		t.Fatalf("预期拒绝含换行符的可见控制台命令: %v", err)
	}
}

func TestMergeEnvironmentCaseOverrideDoesNotDropValue(t *testing.T) {
	t.Setenv("Path", `C:\Windows\System32`)
	env := mergeEnvironment(map[string]string{"PATH": `C:\Custom\Bin`})
	found := false
	for _, entry := range env {
		if strings.HasPrefix(strings.ToUpper(entry), "PATH=") {
			if entry != `PATH=C:\Custom\Bin` {
				t.Fatalf("PATH entry = %q, want PATH=C:\\Custom\\Bin", entry)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("PATH entry missing")
	}
}

// 无窗口的控制台进程无法接收 taskkill 的优雅关闭请求。此时不应按 shutdown.timeout 空等，
// 而应直接强制终止：这里把超时设得很长，若仍在等待则测试会明显超时。
func TestTerminateSkipsGracefulWaitWhenTreeCannotBeSignaled(t *testing.T) {
	spec := supervisorTestSpec(t, "no-window-terminate", "sleep")
	spec.Shutdown.Timeout = time.Minute
	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer killProcessTree(newTreeMember(handle.PID))
	if requestClose(taskkill([]int{handle.PID}, "/T")) {
		t.Fatal("a CREATE_NO_WINDOW process unexpectedly accepted a window close request")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	start := time.Now()
	if err := runner.Terminate(ctx, spec, handle); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("Terminate waited %s for a process that cannot be signaled gracefully", elapsed)
	}
	if !handleExited(handle) {
		t.Fatal("process survived Terminate")
	}
}

// PID 会被系统复用：进程树成员必须按“PID + 创建时间”确认身份，不能只看 PID 是否存在。
func TestTreeMemberIdentityIncludesCreateTime(t *testing.T) {
	self := newTreeMember(os.Getpid())
	if self.createTime == 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}
	if !self.alive() {
		t.Fatal("current process reported as not alive")
	}
	reused := treeMember{pid: self.pid, createTime: self.createTime - 1000}
	if reused.alive() {
		t.Fatal("a member with a different create time must not be treated as the same process")
	}
}

// 后台守护进程没有控制台：辅助命令必须带 CREATE_NO_WINDOW，否则系统会为它新建控制台窗口。
func TestPrepareHelperCommandSuppressesConsole(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "exit", "0")
	prepareHelperCommand(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Fatalf("helper command would open a console window: %+v", cmd.SysProcAttr)
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper command failed to run without a console window: %v", err)
	}
}

// writeForwarder 写出把参数原样转交给本测试程序的批处理，与 npm 等生成的 .cmd 相同。
func writeForwarder(t *testing.T, path string) {
	t.Helper()
	script := "@echo off\r\n\"" + helperExe(t) + "\" -test.run=TestIOHelperProcess -- %*\r\nexit /b %ERRORLEVEL%\r\n"
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readReport(t *testing.T, path string) ioReport {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the program did not run: %v", err)
	}
	var report ioReport
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	return report
}

// runVisibleConsole 用可见控制台模式的命令行运行 spec 并等待其结束。命令行交给真实的 cmd 执行；
// 与正式命令行的唯一区别是 start 加了 /b，避免测试时弹出窗口。
func runVisibleConsole(t *testing.T, spec config.ProcessSpec) error {
	t.Helper()
	spec.Exec.VisibleConsole = true
	cmd := exec.Command("cmd")
	cmd.Dir, cmd.Env = spec.Exec.WorkingDir, mergeEnvironment(spec.Exec.Environment)
	setupSysProcAttr(cmd, false)
	configureVisibleConsoleCommandLine(cmd, spec)
	line := strings.Replace(cmd.SysProcAttr.CmdLine, "start /wait ", "start /b /wait ", 1)
	if line == cmd.SysProcAttr.CmdLine {
		t.Fatalf("unexpected command line: %s", line)
	}
	cmd.SysProcAttr.CmdLine = line
	output, err := cmd.CombinedOutput()
	t.Logf("%s\n%s", line, output)
	return err
}

// 批处理由 cmd 执行，参数中的特殊字符会被它再解释一遍：& 变成另一条命令，%NAME% 被展开，^ 丢失。
// 配置里写的是什么，脚本转交给程序的就应该是什么，与启动方式、命令的写法无关。
func TestBatchArgumentsAreNotInterpretedByCmd(t *testing.T) {
	t.Setenv("PROCCTL_PROBE", "expanded")
	for name, args := range map[string][]string{
		"plain":              {"start", "--port=8080", "a b", `C:\dir\`},
		"separator":          {"http://127.0.0.1/stop?a=1&token=x", "after"},
		"injected command":   {"x&echo injected>injected.txt"},
		"variable":           {"%PROCCTL_PROBE%", "100%", "%d-%m"},
		"escape":             {"^start", "a^b", "a^^b", "^", "a ^& b"},
		"redirection":        {"<in", ">injected.txt", "a|b"},
		"quotes":             {`say "a&b"`, `"&"`},
		"trailing backslash": {`C:\my data\`, "a&b", "last"},
		"backslash percent":  {`C:\%PROCCTL_PROBE%\`, "last"},
		"parentheses":        {"(a)", "!PROCCTL_PROBE!", ")"},
		"empty":              {"", "a&b", ""},
		"unicode":            {"中文&参数", "空 格"},
	} {
		t.Run(name, func(t *testing.T) {
			spec, report := ioSpec(t, "dump")
			dir := filepath.Join(t.TempDir(), "a & b,c=d 100%") // 脚本所在目录同样可能带特殊字符
			requireNoError(t, os.MkdirAll(dir, 0o755))
			requireNoError(t, os.MkdirAll(filepath.Join(spec.Exec.WorkingDir, "bin"), 0o755))
			writeForwarder(t, filepath.Join(dir, "tool.cmd"))
			writeForwarder(t, filepath.Join(spec.Exec.WorkingDir, "bin", "local.cmd"))
			t.Setenv("PATH", dir+";"+os.Getenv("PATH"))
			spec.Exec.Args, spec.Shutdown.Args = args, args
			spec.Exec.Environment["GO_IO_EXIT"] = "7"

			check := func(how string) {
				t.Helper()
				if got := readReport(t, report).Args; !slices.Equal(got, args) {
					t.Errorf("%s: args = %q, want %q", how, got, args)
				}
				requireNoError(t, os.Remove(report))
			}
			for _, command := range []string{
				"tool",                         // 省略扩展名、从 PATH 中找到，与命令写成 npm 时相同
				filepath.Join(dir, "tool.cmd"), // 完整路径
				filepath.Join(dir, "tool"),     // 完整路径，省略扩展名
				`bin\local`,                    // 相对于工作目录，省略扩展名
				`.\bin\local.cmd`,              // 相对于工作目录
			} {
				spec.Exec.Command, spec.Shutdown.Command = command, command
				if exit := startIO(t, spec).Wait(); exit.Code != 7 {
					t.Errorf("start %s: exit = %+v", command, exit)
				}
				check("start " + command)
				if !runShutdownCommand(testCtx(t, 20*time.Second), spec, nil) {
					t.Errorf("shutdown %s: the command did not run", command)
				}
				check("shutdown " + command)
				// 末尾的失败哨兵使退出码固定为 1，on-failure 才能把被关闭的窗口识别为异常退出。
				var exit *exec.ExitError
				if err := runVisibleConsole(t, spec); !errors.As(err, &exit) || exit.ExitCode() != 1 {
					t.Errorf("visible console %s: %v", command, err)
				}
				check("visible console " + command)
			}
			if _, err := os.Stat(filepath.Join(spec.Exec.WorkingDir, "injected.txt")); err == nil {
				t.Error("an argument was executed as a command")
			}
		})
	}
}

// 批处理由外层的 cmd 执行：脚本自己的输出和它调用的程序的输出都要写进配置的文件。
func TestBatchOutputRedirection(t *testing.T) {
	spec, _ := ioSpec(t, "dump")
	dir := spec.Exec.WorkingDir
	writeForwarder(t, filepath.Join(dir, "program.cmd"))
	requireNoError(t, os.WriteFile(filepath.Join(dir, "run.cmd"), []byte("@echo off\r\necho script\r\necho problem>&2\r\ncall \"%~dp0program.cmd\"\r\n"), 0o644))
	spec.Exec.Command, spec.Exec.Args = filepath.Join(dir, "run.cmd"), nil
	spec.Output = config.OutputSpec{Redirect: true, StdoutFile: filepath.Join(dir, "out.log"), StderrFile: filepath.Join(dir, "err.log")}
	if exit := runToExit(t, spec); exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	for path, want := range map[string]string{spec.Output.StdoutFile: "script\nstdout line\n", spec.Output.StderrFile: "problem\nstderr line\n"} {
		if got := fileText(t, path); got != want {
			t.Errorf("%s = %q, want %q", filepath.Base(path), got, want)
		}
	}
}

// cmd /c start /wait 自己总是返回 0。控制器必须得到程序真正的退出码，否则 on-failure（默认策略）看不到任何崩溃。
func TestVisibleConsoleReportsExitCodeOfProgram(t *testing.T) {
	t.Setenv("ERRORLEVEL", "77") // 同名环境变量会盖住 %ERRORLEVEL%，不能影响结果
	const accessViolation = 0xC0000005
	for _, want := range []int{0, 1, 7, accessViolation} {
		args := []string{"a&b", `C:\dir\`}
		spec, report := ioSpec(t, "dump", args...)
		spec.Exec.Environment["GO_IO_EXIT"] = strconv.Itoa(want)
		got := 0
		var exit *exec.ExitError
		if err := runVisibleConsole(t, spec); errors.As(err, &exit) {
			got = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("exit code = %#x, want %#x", got, want)
		}
		if got := readReport(t, report).Args; !slices.Equal(got, args) {
			t.Errorf("args = %q, want %q", got, args)
		}
	}
}

// start 找不到命令时会弹出对话框并一直等待，控制器会以为进程正在运行。与隐藏窗口模式一样，应当直接报告启动失败。
func TestVisibleConsoleRejectsMissingCommand(t *testing.T) {
	dir := t.TempDir()
	requireNoError(t, os.WriteFile(filepath.Join(dir, "local.exe"), nil, 0o644))
	spec := fakeSpec("web")
	for _, command := range []string{"no-such-program", "no-such-program.exe", `C:\no\such\program.exe`, `.\missing`, "missing.cmd", dir} {
		spec.Exec = config.ExecSpec{Command: command, WorkingDir: dir, VisibleConsole: true}
		if handle, err := NewOSProcessRunner().Start(spec, 1); err == nil {
			forceKillTree(handle.PID)
			t.Errorf("%s: started", command)
		}
	}
	for command, want := range map[string]string{
		"local": "local.exe", `.\local`: "local.exe", filepath.Join(dir, "local.exe"): "local.exe", "cmd": "cmd.exe", " cmd.exe ": "cmd.exe",
	} {
		spec.Exec.Command = command
		if got, err := findVisibleCommand(spec); err != nil || !strings.EqualFold(filepath.Base(got), want) {
			t.Errorf("findVisibleCommand(%q) = %q, %v", command, got, err)
		}
	}
}

// 从 PATH 找到的脚本要能通过 %~dp0 定位自己：给命令名加上引号后，cmd 会把它展开成当前目录。
func TestBatchOnPathFindsItsOwnDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tool dir")
	requireNoError(t, os.Mkdir(dir, 0o755))
	requireNoError(t, os.WriteFile(filepath.Join(dir, "whereami.cmd"), []byte("@echo %~dp0>here.txt\r\n"), 0o644))
	t.Setenv("PATH", dir+";"+os.Getenv("PATH"))
	spec := fakeSpec("web")
	spec.Exec = config.ExecSpec{Command: "whereami", WorkingDir: t.TempDir()}
	check := func(how string) {
		t.Helper()
		here := filepath.Join(spec.Exec.WorkingDir, "here.txt")
		data, err := os.ReadFile(here)
		requireNoError(t, err)
		if got := strings.TrimSpace(string(data)); got != dir+`\` {
			t.Errorf("%s: %%~dp0 = %q, want %q", how, got, dir+`\`)
		}
		requireNoError(t, os.Remove(here))
	}
	startIO(t, spec).Wait()
	check("start")
	_ = runVisibleConsole(t, spec)
	check("visible console")
}

func TestCommandFile(t *testing.T) {
	for _, c := range []struct{ path, dir, want string }{
		{`C:\app\run`, `D:\work`, `C:\app\run`},
		{`bin\run`, `D:\work`, `D:\work\bin\run`},
		{`.\run`, `D:\work`, `D:\work\run`},
		{`\bin\run`, `D:\work`, `D:\bin\run`},
		{`C:run`, `D:\work`, `C:run`},
		{`bin\run`, ``, `bin\run`},
		{``, `D:\work`, `D:\work`},
	} {
		if got := commandFile(&exec.Cmd{Path: c.path, Dir: c.dir}); got != c.want {
			t.Errorf("commandFile(%q in %q) = %q, want %q", c.path, c.dir, got, c.want)
		}
	}
}

// 省略扩展名时也要认出批处理：start 直接运行它用的是 cmd /K，脚本结束后窗口不关，永远等不到退出。
func TestLaunchesBatch(t *testing.T) {
	dir, onPath := t.TempDir(), t.TempDir()
	for _, path := range []string{filepath.Join(dir, "local.bat"), filepath.Join(onPath, "tool.cmd"), filepath.Join(onPath, "app.exe"),
		filepath.Join(dir, "both.exe"), filepath.Join(onPath, "both.cmd")} {
		requireNoError(t, os.WriteFile(path, nil, 0o644))
	}
	t.Setenv("PATH", onPath)
	t.Setenv("PATHEXT", ".COM;.EXE;.BAT;.CMD")
	for command, want := range map[string]bool{
		"local": true, "local.bat": true, "tool": true, "TOOL.CMD": true, "missing.cmd": true, filepath.Join(onPath, "tool"): true,
		"app": false, "app.exe": false, "missing": false, "both": false, filepath.Join(onPath, "app"): false,
	} {
		spec := fakeSpec("web")
		spec.Exec = config.ExecSpec{Command: command, WorkingDir: dir, VisibleConsole: true}
		if got := launchesBatch(spec); got != want {
			t.Errorf("launchesBatch(%q) = %v, want %v", command, got, want)
		}
		if got := slices.Contains(buildSpecCommand(spec), "call"); got != want {
			t.Errorf("buildSpecCommand(%q) uses call = %v, want %v", command, got, want)
		}
	}
}

// 可见控制台模式下外层 cmd 的输出不重定向：真实进程在自己的窗口里输出，
// 配置的输出文件既不创建也不占用（加载配置时已对这种写法给出 WARN）。隐藏窗口模式下同一份配置照常生效。
func TestVisibleConsoleLeavesOutputFilesAlone(t *testing.T) {
	dir := t.TempDir()
	output := config.OutputSpec{
		Redirect: true, StdoutFile: filepath.Join(dir, "logs", "out.log"), StderrFile: filepath.Join(dir, "logs", "err.log"),
	}
	visible := exec.Command("cmd")
	visible.Stdout, visible.Stderr = os.Stdout, os.Stderr
	if closers := configureSpecOutput(visible, output, true); len(closers) != 0 || visible.Stdout != nil || visible.Stderr != nil {
		t.Fatalf("visible console: closers = %d, stdout = %v, stderr = %v", len(closers), visible.Stdout, visible.Stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); !os.IsNotExist(err) {
		t.Fatalf("output directory was created for a visible console process: %v", err)
	}

	hidden := exec.Command("cmd")
	closers := configureSpecOutput(hidden, output, false)
	defer closeClosers(closers)
	if len(closers) != 2 || hidden.Stdout == nil || hidden.Stderr == nil {
		t.Fatalf("hidden window: closers = %d, stdout = %v, stderr = %v", len(closers), hidden.Stdout, hidden.Stderr)
	}
	for _, name := range []string{"out.log", "err.log"} {
		if _, err := os.Stat(filepath.Join(dir, "logs", name)); err != nil {
			t.Errorf("%s was not opened: %v", name, err)
		}
	}
}
