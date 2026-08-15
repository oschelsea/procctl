// Package platform 提供平台相关的进程创建辅助（守护进程脱离会话启动）。
package platform

import (
	"os/exec"
	"syscall"
)

// detachedProcessFlag 即 Windows DETACHED_PROCESS 创建标志。
const detachedProcessFlag = 0x00000008

// NewDetachedCommand 创建脱离当前控制台的子进程命令（用于 start 操作拉起守护进程）。
func NewDetachedCommand(exe string, args ...string) *exec.Cmd {
	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcessFlag}
	return cmd
}
