package control

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"procctl/internal/app"
	"procctl/internal/localrpc"
)

// ExitUsage 命令行用法错误的退出码（与 main 中参数解析失败一致）。
const ExitUsage = 2

// rpcClientGrace 逐进程操作的客户端等待时限在控制器处理预算之上追加的余量。
// 客户端时限必须大于控制器处理该请求的预算，否则控制器仍在正常处理时客户端就先报超时。
const rpcClientGrace = 15 * time.Second

// rpcProbeTimeout 确认控制器是否应答的时限。应答 ping 不涉及任何进程操作，正常的控制器立即返回。
const rpcProbeTimeout = 5 * time.Second

// processAction 描述一个 procctl ctl 子命令。
type processAction struct {
	label    string // 输出中使用的动作名
	needName bool   // 是否必须指定进程名
	timeout  time.Duration
}

// processActions procctl ctl 支持的子命令，与交互模式下的同名命令一一对应。
// 后台（守护/服务）模式没有交互终端，这是对单个受管进程执行启停的唯一入口。
var processActions = map[string]processAction{
	"status":   {label: "查询", timeout: 3 * time.Second},
	"start":    {label: "启动", needName: true, timeout: app.RPCProcessOpTimeout + rpcClientGrace},
	"stop":     {label: "停止", needName: true, timeout: app.RPCProcessOpTimeout + rpcClientGrace},
	"restart":  {label: "重启", needName: true, timeout: app.RPCProcessOpTimeout + rpcClientGrace},
	"stop-all": {label: "停止", timeout: app.RPCStopAllTimeout + rpcClientGrace},
}

// ProcessActionNames 返回 procctl ctl 支持的子命令名（按字母序）。
func ProcessActionNames() []string {
	names := make([]string, 0, len(processActions))
	for name := range processActions {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ValidateProcessAction 校验 procctl ctl 的子命令与进程名是否搭配正确。
func ValidateProcessAction(action, name string) error {
	spec, ok := processActions[action]
	if !ok {
		return fmt.Errorf("未知的 ctl 子命令: %s（可用: %s）", action, strings.Join(ProcessActionNames(), ", "))
	}
	if spec.needName && name == "" {
		return fmt.Errorf("ctl %s 需要指定进程名称", action)
	}
	if !spec.needName && action != "status" && name != "" {
		return fmt.Errorf("ctl %s 不接受进程名称: %s", action, name)
	}
	return nil
}

// RunProcessOperation 通过本机 RPC 对运行中控制器管理的进程执行操作，控制器本身保持运行。
func RunProcessOperation(dir, action, name string) int {
	if err := ValidateProcessAction(action, name); err != nil {
		fmt.Fprintln(os.Stderr, "错误："+err.Error())
		return ExitUsage
	}
	spec := processActions[action]
	// 启停请求的时限有几分钟。先确认控制器会应答，失去响应的控制器不必等满时限才报告。
	if _, err := rpcCall(dir, "ping", "", rpcProbeTimeout); err != nil {
		fmt.Fprintln(os.Stderr, "错误："+unavailableMessage(dir, err))
		return ExitError
	}
	response, err := rpcCall(dir, action, name, spec.timeout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：%s请求未完成（控制器可能仍在处理，可用 status 查看）: %v\n", spec.label, err)
		return ExitError
	}
	switch action {
	case "status":
		return reportProcessStatus(response, name)
	case "stop-all":
		return reportStopAll(response)
	default:
		if !response.OK {
			fmt.Fprintf(os.Stderr, "%s %s 失败: %s\n", spec.label, name, response.Error)
			return ExitError
		}
		fmt.Printf("%s %s 成功\n", spec.label, name)
		return ExitOK
	}
}

func reportProcessStatus(response localrpc.Response, name string) int {
	if !response.OK || response.Status == nil {
		fmt.Fprintln(os.Stderr, "错误：状态查询失败:", response.Error)
		return ExitError
	}
	if name == "" {
		printStatusTable(response.Status)
		return ExitOK
	}
	for _, snapshot := range response.Status.Processes {
		if snapshot.Name == name {
			printProcessLine(snapshot)
			return ExitOK
		}
	}
	fmt.Fprintln(os.Stderr, "错误：进程不存在:", name)
	return ExitError
}

// reportStopAll 输出 stop-all 的结果。控制器只回报停止失败的进程，全部成功时结果列表为空。
func reportStopAll(response localrpc.Response) int {
	for _, result := range response.Results {
		if result.Error != "" {
			fmt.Fprintf(os.Stderr, "停止 %s 失败: %s\n", result.Name, result.Error)
			continue
		}
		fmt.Printf("停止 %s 成功\n", result.Name)
	}
	if !response.OK {
		if response.Error != "" {
			fmt.Fprintln(os.Stderr, "错误：停止全部进程失败:", response.Error)
		}
		return ExitError
	}
	fmt.Println("已停止全部受管进程")
	return ExitOK
}
