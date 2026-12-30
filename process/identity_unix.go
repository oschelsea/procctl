//go:build !windows

package process

// createTimeWithoutAccess 只有 Windows 需要：Unix 上读取其他用户进程的创建时间不受限制。
func createTimeWithoutAccess(int) int64 { return 0 }
