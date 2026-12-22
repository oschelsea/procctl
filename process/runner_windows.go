//go:build windows

package process

import (
	"os/exec"
	"strings"
	"syscall"

	"procctl/config"
)

// configureVisibleConsoleCommandLine 使用与 Java 版相同的 cmd 命令行结构，
// 并显式设置 start 的窗口标题。SysProcAttr.CmdLine 可以避免 os/exec 对
// 已包含引号的标题参数进行二次转义。
func configureVisibleConsoleCommandLine(cmd *exec.Cmd, spec config.ProcessSpec) {
	if !spec.Exec.VisibleConsole {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	title := visibleConsoleTitle(spec)
	parts := []string{
		"cmd", "/d", "/c", "start", "/wait",
		quoteCmdArg(title),
	}
	if isBatchCommand(spec.Exec.Command) {
		parts = append(parts, "cmd", "/d", "/c", "call", quoteCmdArg(spec.Exec.Command))
	} else {
		parts = append(parts, quoteCmdArg(spec.Exec.Command))
	}
	for _, arg := range spec.Exec.Args {
		parts = append(parts, quoteVisibleConsoleArg(arg))
	}
	if isBatchCommand(spec.Exec.Command) {
		// & 位于 start /wait 命令之后，由外层 cmd 执行失败哨兵；
		// 不加 ^，否则它会被传入内层 cmd，start 本身仍返回 0。
		parts = append(parts, "&", "exit", "/b", "1")
	}
	cmd.SysProcAttr.CmdLine = strings.Join(parts, " ")
}

// quoteVisibleConsoleArg 保持普通参数的原始形式，避免批处理脚本将
// "-m" 识别成带引号的值；只有包含空格或 cmd 特殊字符时才加引号。
func quoteVisibleConsoleArg(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t&|<>^()\"%!\r\n") {
		return arg
	}
	return quoteCmdArg(arg)
}

// hideHelperWindow 让控制器自己拉起的辅助命令（taskkill、shutdown.command）不创建控制台窗口。
// 后台守护进程没有控制台，直接启动控制台程序时系统会为它新建一个，表现为桌面上闪过黑窗。
func hideHelperWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
