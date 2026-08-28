//go:build windows

package app

import (
	"io"
	"os"

	"golang.org/x/sys/windows"
)

const enableVirtualTerminalProcessing uint32 = 0x0004

// enableConsoleColor 启用 Windows 控制台的 ANSI/Virtual Terminal Processing。
// 被重定向到文件或管道时 GetConsoleMode 会失败，此时不输出 ANSI 控制符。
func enableConsoleColor(writer io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	file, ok := writer.(*os.File)
	if !ok {
		return false
	}
	h := windows.Handle(file.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return false
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true
	}
	if err := windows.SetConsoleMode(h, mode|enableVirtualTerminalProcessing); err != nil {
		return false
	}
	return true
}
