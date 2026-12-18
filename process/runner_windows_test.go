//go:build windows

package process

import (
	"os/exec"
	"reflect"
	"strings"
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
