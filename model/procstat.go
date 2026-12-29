package model

import (
	"strconv"
	"strings"
)

// statShowsExited 根据 /proc/<pid>/stat 的内容判断进程是否已经退出、只差父进程回收（僵尸进程）。
//
// 命令名在括号中，可以包含空格和括号，因此从最后一个右括号之后数起：其后依次是状态（第 3 个字段）……
// 线程数（第 20 个字段）。主线程先于其他线程结束的进程同样显示为 Z，但它仍在运行，线程数大于 1。
func statShowsExited(stat string) bool {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return false
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 18 || !strings.Contains("ZXx", fields[0]) {
		return false
	}
	threads, err := strconv.Atoi(fields[17])
	return err == nil && threads <= 1
}
