//go:build windows

package model

import "github.com/shirou/gopsutil/v4/process"

// IsPidAlive 判断指定 PID 的进程是否存活（Windows）。
func IsPidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	ok, _ := process.PidExists(int32(pid))
	return ok
}
