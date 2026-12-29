//go:build !linux

package process

// bootRelativeCreateTime 其他平台报告的创建时间本身就不受时钟校正影响，无需换一种表示。
func bootRelativeCreateTime(int) int64 { return 0 }
