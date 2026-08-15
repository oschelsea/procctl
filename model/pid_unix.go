//go:build !windows

package model

import "syscall"

// IsPidAlive 判断指定 PID 的进程是否存活（Unix）。
func IsPidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
