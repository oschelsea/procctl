//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// newDetachedCommand 创建脱离当前会话的子进程命令（用于 start 操作拉起守护进程）。
func newDetachedCommand(exe string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}
