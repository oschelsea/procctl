//go:build windows

package process

import (
	"context"
	"os"
	"os/exec"
	"reflect"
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
	want := `cmd /d /c start /wait "云管 Nacos" cmd /d /c call "D:\MapGIS Cloud\bin\startup.cmd" -m standalone & exit /b 1`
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
	if _, err := NewOSProcessRunner().Start(spec, 1); err == nil {
		t.Fatal("预期拒绝含换行符的可见控制台参数")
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
func TestHideHelperWindowSuppressesConsole(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "exit", "0")
	hideHelperWindow(cmd)
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Fatalf("helper command would open a console window: %+v", cmd.SysProcAttr)
	}
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper command failed to run without a console window: %v", err)
	}
}
