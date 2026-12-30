package main

import (
	"syscall"

	"golang.org/x/sys/windows"
)

// suspendProcess 挂起进程的全部线程，使它不再响应，但仍占着实例锁与 RPC 端点。
func suspendProcess(pid int) error {
	const processSuspendResume = 0x0800
	handle, err := windows.OpenProcess(processSuspendResume, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	if status, _, _ := syscall.NewLazyDLL("ntdll.dll").NewProc("NtSuspendProcess").Call(uintptr(handle)); status != 0 {
		return windows.NTStatus(status)
	}
	return nil
}
