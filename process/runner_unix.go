//go:build !windows

package process

import (
	"os/exec"

	"procctl/config"
)

// configureVisibleConsoleCommandLine 非 Windows 平台无需设置 Windows 命令行。
func configureVisibleConsoleCommandLine(_ *exec.Cmd, _ config.ProcessSpec) {}
