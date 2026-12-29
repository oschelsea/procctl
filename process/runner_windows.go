//go:build windows

package process

import (
	"os"
	"os/exec"
	"path/filepath"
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
	batch := launchesBatch(spec)
	parts := []string{
		"cmd", "/d", "/c", "start", "/wait",
		quoteCmdArg(title),
	}
	if batch {
		parts = append(parts, "cmd", "/d", "/c", "call", quoteCmdArg(spec.Exec.Command))
	} else {
		parts = append(parts, quoteCmdArg(spec.Exec.Command))
	}
	for _, arg := range spec.Exec.Args {
		parts = append(parts, quoteVisibleConsoleArg(arg, batch))
	}
	if batch {
		// & 位于 start /wait 命令之后，由外层 cmd 执行失败哨兵；
		// 不加 ^，否则它会被传入内层 cmd，start 本身仍返回 0。
		parts = append(parts, "&", "exit", "/b", "1")
	}
	cmd.SysProcAttr.CmdLine = strings.Join(parts, " ")
}

// quoteVisibleConsoleArg 保持普通参数的原始形式，避免批处理脚本将
// "-m" 识别成带引号的值；只有包含空格或 cmd 特殊字符时才加引号。
// 批处理的参数由 cmd 拆分，可执行文件的参数由它自己拆分，两者的转义规则不同。
func quoteVisibleConsoleArg(arg string, batch bool) string {
	if arg != "" && !strings.ContainsAny(arg, " \t&|<>^()\"%!\r\n") {
		return arg
	}
	if batch {
		return quoteCmdArg(arg)
	}
	return quoteProgramArg(arg)
}

// quoteProgramArg 转义经由 cmd 传给可执行文件的参数，需要依次通过两层解析：
//   - 目标程序按 C 运行库规则拆分命令行，引号及其前面的反斜杠要转义，否则 "C:\my data\" 结尾的 \"
//     被当作字面引号，后面的参数会并入这一个。写成 "" 的引号在各运行库中解析不一致，不能使用；
//   - cmd 先处理一遍元字符，因此全部加 ^，包括引号：cmd 不认识 \"，若让引号切换它的引用状态，
//     参数中的 & 等字符就可能暴露出来被当作命令分隔符。
func quoteProgramArg(arg string) string {
	var result strings.Builder
	for _, r := range syscall.EscapeArg(strings.NewReplacer("\r", "", "\n", "").Replace(arg)) {
		if strings.ContainsRune("&|<>^()\"%!", r) {
			result.WriteByte('^')
		}
		result.WriteRune(r)
	}
	return result.String()
}

// configureBatchCommandLine 为直接启动的批处理（.bat/.cmd，包括由 npm 等省略扩展名的命令解析到的）构造命令行。
//
// 批处理由系统隐式交给 cmd 执行，而 os/exec 只按可执行文件的规则加引号：参数中的 & 会把后面的内容变成另一条命令，
// %NAME% 会被展开，^ 会丢失；脚本路径和某个参数都含空格时，cmd 还会把引号剥错，脚本根本不会运行。
func configureBatchCommandLine(cmd *exec.Cmd, args []string) {
	if cmd.Err != nil || !filepath.IsAbs(cmd.Path) {
		return
	}
	script, err := exec.LookPath(cmd.Path) // 补上省略的扩展名
	if err != nil || !isBatchCommand(script) {
		return
	}
	shell := os.Getenv("ComSpec")
	if shell == "" {
		shell = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	parts := []string{quoteBatchArg(script)}
	for _, arg := range args {
		parts = append(parts, quoteBatchArg(arg))
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// /s 使 cmd 只去掉最外层的一对引号，里面的内容原样执行。
	cmd.SysProcAttr.CmdLine = `cmd /d /s /c "` + strings.Join(parts, " ") + `"`
	cmd.Path = shell
}

// quoteBatchArg 转义直接传给批处理的参数。普通参数不加引号，脚本中的 if "%1"=="start" 才能照常工作。
// 脚本常用 %* 把参数原样转交给可执行文件，因此还要按 C 运行库的规则把引号之前的反斜杠加倍，
// 否则以反斜杠结尾的 "C:\my data\" 会吞掉后面的参数。
func quoteBatchArg(arg string) string {
	quoted := quoteVisibleConsoleArg(arg, true)
	if quoted == arg {
		return arg
	}
	var result strings.Builder
	backslashes := 0
	for _, r := range quoted {
		switch r {
		case '\\':
			backslashes++
		case '"':
			result.WriteString(strings.Repeat(`\`, backslashes))
			backslashes = 0
		default:
			backslashes = 0
		}
		result.WriteRune(r)
	}
	return result.String()
}

// prepareHelperCommand 让控制器自己拉起的辅助命令（taskkill、shutdown.command）不创建控制台窗口。
// 后台守护进程没有控制台，直接启动控制台程序时系统会为它新建一个，表现为桌面上闪过黑窗。
func prepareHelperCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
}
