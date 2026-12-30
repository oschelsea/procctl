//go:build !windows

package main

import "syscall"

// suspendProcess 挂起进程，使它不再响应，但仍占着实例锁与 RPC 端点。
func suspendProcess(pid int) error { return syscall.Kill(pid, syscall.SIGSTOP) }
