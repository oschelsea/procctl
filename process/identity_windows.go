//go:build windows

package process

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// createTimeWithoutAccess 从系统进程表读取 pid 的创建时间（毫秒时间戳），不需要打开该进程；没有这个进程时返回 0。
//
// 普通用户打不开其他用户或以更高权限运行的进程，也就读不到它的创建时间。不能因此当它已经退出：
// 那样会移除遗留进程的登记并报告停止成功，有权限的用户之后也认不出它了。
func createTimeWithoutAccess(pid int) int64 {
	for size := uint32(1 << 20); ; {
		buffer := make([]uint64, size/8) // 保证结构体的对齐
		var needed uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buffer[0]), size, &needed)
		if err == windows.STATUS_INFO_LENGTH_MISMATCH && needed >= size {
			size = needed + 1<<16 // 两次查询之间可能又有新进程
			continue
		}
		if err != nil {
			return 0
		}
		for offset := uintptr(0); ; {
			entry := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Add(unsafe.Pointer(&buffer[0]), offset))
			if entry.UniqueProcessID == uintptr(pid) {
				if entry.NumberOfThreads == 0 {
					return 0 // 已经退出，只是还有句柄没有关闭
				}
				created := windows.Filetime{LowDateTime: uint32(entry.CreateTime), HighDateTime: uint32(entry.CreateTime >> 32)}
				return created.Nanoseconds() / 1e6
			}
			if entry.NextEntryOffset == 0 {
				return 0
			}
			offset += uintptr(entry.NextEntryOffset)
		}
	}
}
