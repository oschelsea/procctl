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
	parts := []string{
		"cmd", "/d", "/c", "start", "/wait",
		quoteCmdArg(visibleConsoleTitle(spec)),
	}
	if launchesBatch(spec) {
		// 内层 cmd 收到的命令行与直接启动批处理时完全相同，外层 cmd 再多解析一遍，因此整体加 ^。
		// 内层不使用 call：它会把引号内的 ^ 加倍，并把 %NAME% 再展开一次，脚本得到的参数就与配置不一致了。
		// & 位于 start /wait 命令之后，由外层 cmd 执行失败哨兵；
		// 不加 ^，否则它会被传入内层 cmd，start 本身仍返回 0。
		parts = append(parts, "cmd", "/d", "/s", "/c",
			escapeCmdMeta(batchCommandLine(spec.Exec.Command, spec.Exec.Args)), "&", "exit", "/b", "1")
	} else {
		parts = append(parts, quoteCmdArg(spec.Exec.Command))
		for _, arg := range spec.Exec.Args {
			parts = append(parts, quoteProgramArg(arg))
		}
		// cmd /c start /wait 无论程序怎样退出都返回 0，程序的退出码只留在 cmd 的 ERRORLEVEL 中；
		// 不带参数的 exit 以它作为返回值。没有这一步，on-failure 永远看不到程序崩溃。
		parts = append(parts, "&", "exit")
	}
	cmd.SysProcAttr.CmdLine = strings.Join(parts, " ")
}

// cmdMetaChars 是 cmd 会另作解释的字符。
const cmdMetaChars = "&|<>^()\"%!"

// isPlainCmdArg 判断参数能否不加引号直接写进 cmd 命令行。普通参数保持原始形式，
// 脚本中的 if "%1"=="start" 才能照常工作；只有包含空格或 cmd 特殊字符时才加引号。
func isPlainCmdArg(arg string) bool {
	return arg != "" && !strings.ContainsAny(arg, cmdMetaChars+" \t\r\n")
}

// escapeCmdMeta 给每个元字符加 ^，使整段文本原样通过一遍 cmd 解析。
// 引号也要加：不让它切换 cmd 的引用状态，引号内外的字符才能按同一种方式处理。
func escapeCmdMeta(text string) string {
	var result strings.Builder
	for _, r := range text {
		if strings.ContainsRune(cmdMetaChars, r) {
			result.WriteByte('^')
		}
		result.WriteRune(r)
	}
	return result.String()
}

// quoteProgramArg 转义经由 cmd 传给可执行文件的参数，需要依次通过两层解析：
//   - 目标程序按 C 运行库规则拆分命令行，引号及其前面的反斜杠要转义，否则 "C:\my data\" 结尾的 \"
//     被当作字面引号，后面的参数会并入这一个。写成 "" 的引号在各运行库中解析不一致，不能使用；
//   - cmd 先处理一遍元字符，因此全部加 ^，包括引号：cmd 不认识 \"，若让引号切换它的引用状态，
//     参数中的 & 等字符就可能暴露出来被当作命令分隔符。
func quoteProgramArg(arg string) string {
	if isPlainCmdArg(arg) {
		return arg
	}
	return escapeCmdMeta(syscall.EscapeArg(strings.NewReplacer("\r", "", "\n", "").Replace(arg)))
}

// configureBatchCommandLine 为直接启动的批处理（.bat/.cmd，包括由 npm 等省略扩展名的命令解析到的）构造命令行。
//
// 批处理由系统隐式交给 cmd 执行，而 os/exec 只按可执行文件的规则加引号：参数中的 & 会把后面的内容变成另一条命令，
// %NAME% 会被展开，^ 会丢失；脚本路径和某个参数都含空格时，cmd 还会把引号剥错，脚本根本不会运行。
func configureBatchCommandLine(cmd *exec.Cmd, args []string) {
	if cmd.Err != nil {
		return
	}
	script, err := exec.LookPath(commandFile(cmd)) // 补上省略的扩展名
	if err != nil || !isBatchCommand(script) {
		return // 找不到的命令交给 os/exec 报错
	}
	shell := os.Getenv("ComSpec")
	if shell == "" {
		shell = filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CmdLine = "cmd /d /s /c " + batchCommandLine(script, args)
	cmd.Path = shell
}

// commandFile 返回命令文件的完整路径。相对路径由系统按子进程的工作目录解释（与 os/exec 的规则一致），
// 而不是控制器自己的当前目录；"\bin\run" 这样缺少盘符的路径取工作目录所在的盘。
func commandFile(cmd *exec.Cmd) string {
	path := cmd.Path
	switch {
	case filepath.IsAbs(path) || filepath.VolumeName(path) != "" || cmd.Dir == "":
		return path
	case path != "" && os.IsPathSeparator(path[0]):
		return filepath.VolumeName(cmd.Dir) + path
	default:
		return filepath.Join(cmd.Dir, path)
	}
}

// batchCommandLine 返回 cmd /s /c 之后的部分。/s 使 cmd 只去掉最外层的一对引号，里面的内容原样执行。
func batchCommandLine(script string, args []string) string {
	parts := []string{quoteBatchScript(script)}
	for _, arg := range args {
		parts = append(parts, quoteBatchArg(arg))
	}
	return `"` + strings.Join(parts, " ") + `"`
}

// quoteBatchScript 转义脚本路径。cmd 在逗号、分号、等号处也会截断命令名，路径一律加引号；
// 只有名称、要从 PATH 中查找的命令（npm）不能加，否则脚本中的 %~dp0 会得到当前目录，而不是脚本所在目录。
func quoteBatchScript(script string) string {
	if isPlainCmdArg(script) && !strings.ContainsAny(script, `\/:,;=`) {
		return script
	}
	return quoteCmdArg(script)
}

// quoteBatchArg 转义传给批处理的参数。批处理的参数由 cmd 拆分，规则与可执行文件不同。
// 脚本常用 %* 把参数原样转交给可执行文件，因此还要按 C 运行库的规则把引号之前的反斜杠加倍，
// 否则以反斜杠结尾的 "C:\my data\" 会吞掉后面的参数。
func quoteBatchArg(arg string) string {
	if isPlainCmdArg(arg) {
		return arg
	}
	var result strings.Builder
	backslashes := 0
	for _, r := range quoteCmdArg(arg) {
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
