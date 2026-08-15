//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// detachedProcess 即 Windows DETACHED_PROCESS 创建标志。
const detachedProcessFlag = 0x00000008

// newDetachedCommand 创建脱离当前控制台的子进程命令（用于 start 操作拉起守护进程）。
func newDetachedCommand(exe string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcessFlag}
	return cmd
}
