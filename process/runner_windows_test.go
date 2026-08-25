//go:build windows

package process

import (
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"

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
	want := []string{"cmd", "/d", "/c", "start", "/wait", "", "cmd", "/d", "/c", "call", `D:\MapGIS Cloud\bin\startup.cmd`, "-m", "standalone", "&", "exit", "/b", "1"}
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
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	configureVisibleConsoleCommandLine(cmd, spec)
	want := `cmd /d /c start /wait "云管 Nacos" cmd /d /c call "D:\MapGIS Cloud\bin\startup.cmd" -m standalone & exit /b 1`
	if got := cmd.SysProcAttr.CmdLine; got != want {
		t.Fatalf("命令行 = %q，want %q", got, want)
	}
	if !strings.Contains(cmd.SysProcAttr.CmdLine, `"云管 Nacos"`) {
		t.Fatal("可见控制台命令行未包含窗口标题")
	}
}
