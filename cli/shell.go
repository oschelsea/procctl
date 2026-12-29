package cli

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"
	"unicode"

	"procctl/process"
)

// 交互模式下各命令的处理预算，与后台模式的 RPC 预算一致（见 internal/app 的 RPC*Timeout）。
const (
	processOpTimeout = 2 * time.Minute
	stopAllTimeout   = 5 * time.Minute // 按依赖层逐层停止，耗时可累加到多个 shutdown.timeout
	reloadTimeout    = 5 * time.Minute
)

type Shell struct {
	controller *process.Controller
	reload     func(context.Context) ([]process.ReloadResult, error)
}

func NewShell(controller *process.Controller) *Shell { return &Shell{controller: controller} }

// SetReloader 设置 reload 命令的执行入口：重新读取配置文件并应用变化。
func (s *Shell) SetReloader(reload func(context.Context) ([]process.ReloadResult, error)) {
	s.reload = reload
}

func (s *Shell) Run() {
	slog.Info("进程控制器已启动，输入 'help' 查看可用命令")
	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("> ")
		if !scanner.Scan() {
			return
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if strings.EqualFold(line, "exit") || strings.EqualFold(line, "quit") {
			return
		}
		s.processCommand(line)
	}
}

func (s *Shell) processCommand(line string) {
	command, name := splitShellCommand(line)
	timeout := processOpTimeout
	if command == "stop-all" {
		timeout = stopAllTimeout
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	switch command {
	case "help":
		s.showHelp()
	case "status", "list":
		s.showStatus(name)
	case "start":
		s.printResult("启动", name, s.controller.StartProcess(ctx, name))
	case "stop":
		s.printResult("停止", name, s.controller.StopProcess(ctx, name))
	case "restart":
		s.printResult("重启", name, s.controller.RestartProcess(ctx, name))
	case "stop-all":
		// StopAll 只返回停止失败的进程；全部成功时也要给出明确反馈。
		results := s.controller.StopAll(ctx)
		for _, result := range results {
			s.printResult("停止", result.Name, result.Err)
		}
		if len(results) == 0 {
			fmt.Println("已停止全部受管进程")
		}
	case "reload":
		s.reloadConfig()
	default:
		fmt.Println("未知命令: " + command + "，输入 'help' 查看可用命令")
	}
}

func (s *Shell) showHelp() {
	fmt.Println("可用命令:")
	fmt.Println("  status [name] / list")
	fmt.Println("  start <name>")
	fmt.Println("  stop <name>")
	fmt.Println("  restart <name>")
	fmt.Println("  stop-all")
	fmt.Println("  reload                 重新读取配置文件，只处理有变化的进程")
	fmt.Println("  exit / quit")
}

func (s *Shell) reloadConfig() {
	if s.reload == nil {
		fmt.Println("当前运行方式不支持 reload")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), reloadTimeout)
	defer cancel()
	results, err := s.reload(ctx)
	if err != nil {
		fmt.Printf("重载配置失败，未做任何变更: %v\n", err)
		return
	}
	PrintReloadResults(os.Stdout, results)
}

func (s *Shell) showStatus(name string) {
	if name != "" {
		snapshot, ok := s.controller.Snapshot(name)
		if !ok {
			fmt.Println("进程不存在: " + name)
			return
		}
		printSnapshot(snapshot)
		return
	}
	for _, snapshot := range s.controller.Snapshots() {
		printSnapshot(snapshot)
	}
}

func printSnapshot(snapshot process.ProcessSnapshot) {
	fmt.Printf("%-24s status=%-18s desired=%-4s health=%-10s pid=%-8d generation=%d restarts=%d",
		snapshot.Name, snapshot.Phase, snapshot.DesiredState, snapshot.Health, snapshot.PID, snapshot.Generation, snapshot.RestartCount)
	if snapshot.LastError != "" {
		fmt.Printf(" error=%q", snapshot.LastError)
	}
	fmt.Println()
}

func (s *Shell) printResult(action, name string, err error) {
	if name == "" {
		fmt.Printf("%s失败：未指定进程名称\n", action)
		return
	}
	if err != nil {
		fmt.Printf("%s %s 失败: %v\n", action, name, err)
		return
	}
	fmt.Printf("%s %s 成功\n", action, name)
}

func splitShellCommand(line string) (string, string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", ""
	}
	idx := strings.IndexFunc(trimmed, unicode.IsSpace)
	if idx < 0 {
		return strings.ToLower(trimmed), ""
	}
	return strings.ToLower(trimmed[:idx]), strings.TrimSpace(trimmed[idx:])
}
