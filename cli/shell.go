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

type Shell struct {
	controller *process.Controller
}

func NewShell(controller *process.Controller) *Shell { return &Shell{controller: controller} }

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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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
		for _, result := range s.controller.StopAll(ctx) {
			s.printResult("停止", result.Name, result.Err)
		}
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
	fmt.Println("  exit / quit")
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
