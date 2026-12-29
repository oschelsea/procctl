//go:build !windows

package process

import (
	"os/exec"
	"syscall"

	"procctl/config"
)

// configureVisibleConsoleCommandLine 非 Windows 平台无需设置 Windows 命令行。
func configureVisibleConsoleCommandLine(_ *exec.Cmd, _ config.ProcessSpec) {}

// configureBatchCommandLine 非 Windows 平台没有批处理命令行的转义问题。
func configureBatchCommandLine(_ *exec.Cmd, _ []string) {}

// prepareHelperCommand 让 shutdown.command 成为独立进程组的组长：需要中止它时可以连同它启动的进程一起终止
// （见 forceKillTree），在终端按 Ctrl+C 时它也不会先于控制器收到信号。
func prepareHelperCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
