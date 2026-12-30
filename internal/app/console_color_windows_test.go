package app

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// TestConsoleColorHelper 不是测试：在自己的控制台里检查 enableConsoleColor，以退出码报告是否启用了颜色。
func TestConsoleColorHelper(t *testing.T) {
	if os.Getenv("GO_CONSOLE_COLOR_HELPER") != "1" {
		return
	}
	console, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		os.Exit(3)
	}
	enabled := enableConsoleColor(console)
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(console.Fd()), &mode); err != nil {
		os.Exit(4)
	}
	switch {
	case !enabled:
		os.Exit(10)
	case mode&enableVirtualTerminalProcessing == 0:
		os.Exit(5) // 说是启用了，控制台却不会解释控制符
	}
	os.Exit(11)
}

// 测试自身的 stderr 通常不是终端，NO_COLOR 是否有效要在真正的控制台里才看得出来。
func TestNoColorInRealConsole(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for value, want := range map[string]int{"": 11, "1": 10} {
		cmd := exec.Command(exe, "-test.run=^TestConsoleColorHelper$")
		cmd.Env = append(os.Environ(), "GO_CONSOLE_COLOR_HELPER=1", "NO_COLOR="+value)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_CONSOLE}
		_ = cmd.Run()
		if got := cmd.ProcessState.ExitCode(); got != want {
			t.Errorf("NO_COLOR=%q: exit code = %d, want %d", value, got, want)
		}
	}
}
