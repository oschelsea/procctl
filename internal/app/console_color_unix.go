//go:build !windows

package app

import "io"

// enableConsoleColor 非 Windows 平台保持默认行为；本项目的彩色支持面向 Windows 控制台。
func enableConsoleColor(_ io.Writer) bool { return false }
