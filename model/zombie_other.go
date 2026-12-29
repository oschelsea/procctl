//go:build !linux

package model

// IsZombie 其他平台的孤儿进程总会被系统回收，不需要区分。
func IsZombie(int) bool { return false }
