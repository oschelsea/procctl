package control

import (
	"errors"
	"fmt"
	"os"

	"procctl/cli"
	"procctl/internal/app"
	"procctl/process"
)

// RunReloadOperation 让运行中的控制器重新读取配置文件，只处理新增、删除或配置有变化的进程，
// 其余进程保持运行。configExplicit 表示 configFile 是否由用户在命令行显式指定。
//
// 退出码：0 表示新配置已生效且所有受影响的进程处理成功；1 表示配置未能加载或校验不通过
// （此时没有任何进程受影响），或配置已生效但有进程处理失败。
func RunReloadOperation(configFile string, configExplicit bool, dir string) int {
	status, err := queryControllerStatus(dir)
	if rpcDenied(err) {
		fmt.Fprintln(os.Stderr, "错误："+rpcDeniedMessage)
		return ExitError
	}
	if status == nil {
		fmt.Fprintln(os.Stderr, "错误：进程控制器未运行，无法重载配置（用 start 启动控制器）")
		return ExitError
	}
	// reload 重新读取的是控制器启动时使用的那个文件；换一个文件等于换一套进程清单，应当走 restart。
	if configExplicit && status.ConfigFile != "" && !sameFilePath(status.ConfigFile, configFile) {
		fmt.Fprintf(os.Stderr, "错误：reload 只会重新读取控制器正在使用的配置文件 %s；\n要改用 %s，请执行 procctl restart %s\n",
			status.ConfigFile, configFile, configFile)
		return ExitError
	}
	response, err := rpcCall(dir, "reload", "", app.RPCReloadTimeout+rpcClientGrace)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：重载请求未完成（控制器可能仍在处理，可用 status 查看）:", err)
		return ExitError
	}
	if !response.OK && len(response.Results) == 0 {
		fmt.Fprintln(os.Stderr, "错误：重载配置失败，未做任何变更:", response.Error)
		return ExitError
	}
	fmt.Printf("配置已重载: %s\n", status.ConfigFile)
	results := make([]process.ReloadResult, 0, len(response.Results))
	for _, entry := range response.Results {
		result := process.ReloadResult{Name: entry.Name, Action: process.ReloadAction(entry.Action), Started: entry.Started}
		if entry.Error != "" {
			result.Err = errors.New(entry.Error)
		}
		results = append(results, result)
	}
	if failed := cli.PrintReloadResults(os.Stdout, results); failed > 0 || !response.OK {
		return ExitError
	}
	return ExitOK
}
