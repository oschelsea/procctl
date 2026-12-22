//go:build !windows

package process

import (
	"os/exec"

	"procctl/config"
)

// configureVisibleConsoleCommandLine 非 Windows 平台无需设置 Windows 命令行。
func configureVisibleConsoleCommandLine(_ *exec.Cmd, _ config.ProcessSpec) {}

// hideHelperWindow 非 Windows 平台没有控制台窗口，无需处理。
func hideHelperWindow(_ *exec.Cmd) {}
