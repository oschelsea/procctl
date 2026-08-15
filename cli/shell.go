// Package cli 提供交互式命令行界面。
package cli

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"

	"procctl/model"
	"procctl/process"
)

// Shell 交互式命令行。
type Shell struct {
	pm      *process.ProcessManager
	cleaner *process.ProcessCleaner
}

// NewShell 创建交互式命令行。
func NewShell(pm *process.ProcessManager, cleaner *process.ProcessCleaner) *Shell {
	return &Shell{pm: pm, cleaner: cleaner}
}

// Run 启动交互式命令循环。
func (s *Shell) Run() {
	slog.Info("进程控制器已启动，输入 'help' 查看可用命令")
	scanner := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("> ")
		if !scanner.Scan() {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if lower == "exit" || lower == "quit" {
			break
		}
		s.processCommand(line)
	}
}

func (s *Shell) processCommand(line string) {
	parts := strings.SplitN(line, " ", 2)
	cmd := strings.ToLower(parts[0])
	args := ""
	if len(parts) > 1 {
		args = strings.TrimSpace(parts[1])
	}

	switch cmd {
	case "help":
		s.showHelp()
	case "status":
		s.showStatus(args)
	case "start":
		if args != "" {
			if mp := s.pm.GetProcess(args); mp != nil {
				mp.ResetRestartCount()
			}
			s.pm.StartProcess(args)
		} else {
			fmt.Println("请指定要启动的进程名称")
		}
	case "stop":
		if args != "" {
			s.pm.StopProcess(args)
		} else {
			fmt.Println("请指定要停止的进程名称")
		}
	case "restart":
		if args != "" {
			if mp := s.pm.GetProcess(args); mp != nil {
				mp.ResetRestartCount()
			}
			s.pm.RestartProcess(args)
		} else {
			fmt.Println("请指定要重启的进程名称")
		}
	case "list":
		s.listProcesses()
	case "stop-all":
		s.pm.StopAll()
		fmt.Println("已停止所有运行中的进程")
	case "cleanup":
		s.cleanup()
	default:
		fmt.Println("未知命令: " + cmd + "，输入 'help' 查看可用命令")
	}
}

func (s *Shell) showHelp() {
	fmt.Println("可用命令:")
	fmt.Println("  help                  - 显示帮助信息")
	fmt.Println("  status [processName]  - 显示进程状态（不指定进程名则显示所有进程）")
	fmt.Println("  list                  - 列出所有进程")
	fmt.Println("  start <processName>   - 启动指定进程")
	fmt.Println("  stop <processName>    - 停止指定进程")
	fmt.Println("  restart <processName> - 重启指定进程")
	fmt.Println("  stop-all              - 停止所有运行中的进程")
	fmt.Println("  cleanup               - 清理上次未正常关闭的进程")
	fmt.Println("  exit/quit             - 退出程序")
	fmt.Println("\n程序启动参数:")
	fmt.Println("  procctl [config.yml] [options]")
	fmt.Println("  --cleanup 或 -c         - 仅执行清理操作，不启动进程控制器")
	fmt.Println("  --daemon 或 -d          - 以守护进程模式运行（无交互式命令行）")
	fmt.Println("  --help 或 -h            - 显示帮助信息")
	fmt.Println("  --version 或 -v         - 显示版本号")
	fmt.Println("\n环境变量:")
	fmt.Println("  dataDir=<dir>           - 指定数据目录，用于锁文件与 PID 注册表（默认：data）")
	fmt.Println("  loggingDir=<dir>        - 指定日志文件目录（默认：logs）")
	fmt.Println("  LOG_LEVEL=<level>       - 指定日志级别：debug/info/warn/error（默认：info）")
}

func (s *Shell) showStatus(name string) {
	if name != "" {
		mp := s.pm.GetProcess(name)
		if mp == nil {
			fmt.Println("进程不存在: " + name)
			return
		}
		s.printProcessStatus(mp)
		return
	}
	for _, mp := range s.sortedProcesses() {
		s.printProcessStatus(mp)
		fmt.Println()
	}
}

func (s *Shell) printProcessStatus(mp *model.ManagedProcess) {
	cfg := mp.Config()
	display := cfg.DisplayName
	if display == "" {
		display = "未设置"
	}
	fmt.Println("进程名称: " + cfg.Name)
	fmt.Println("显示名称: " + display)
	fmt.Println("状态: " + mp.GetStatus().Text())
	if mp.GetPid() > 0 {
		fmt.Printf("PID: %d\n", mp.GetPid())
	} else {
		fmt.Println("PID: 未知")
	}
	if !mp.GetStartTime().IsZero() {
		fmt.Println("启动时间: " + mp.GetStartTime().Format("2006-01-02 15:04:05"))
	} else {
		fmt.Println("启动时间: 未启动")
	}
	fmt.Printf("重启次数: %d\n", mp.GetRestartCount())
	fmt.Println("自动启动: " + yesNo(cfg.IsAutoStart()))
	fmt.Println("自动重启: " + yesNo(cfg.IsAutoRestart()))
}

func (s *Shell) listProcesses() {
	fmt.Println("所有进程:")
	for _, mp := range s.sortedProcesses() {
		fmt.Printf("  %s - %d, status: %s, enabled: %v\n",
			mp.Config().Name, mp.GetPid(), mp.GetStatus().Text(), mp.Config().IsEnabled())
	}
}

// sortedProcesses 按优先级、名称排序返回所有进程，保证输出顺序稳定。
func (s *Shell) sortedProcesses() []*model.ManagedProcess {
	list := make([]*model.ManagedProcess, 0, len(s.pm.GetAllProcesses()))
	for _, mp := range s.pm.GetAllProcesses() {
		list = append(list, mp)
	}
	sort.SliceStable(list, func(i, j int) bool {
		pi, pj := list[i].Config().GetPriority(), list[j].Config().GetPriority()
		if pi != pj {
			return pi < pj
		}
		return list[i].Config().Name < list[j].Config().Name
	})
	return list
}

func (s *Shell) cleanup() {
	s.cleaner.CleanupOrphanedProcesses(s.pm)
	fmt.Println("进程清理操作完成")
}

func yesNo(b bool) string {
	if b {
		return "是"
	}
	return "否"
}
