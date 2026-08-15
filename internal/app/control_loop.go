package app

import (
	"log/slog"
	"os"
	"strings"
	"time"

	"procctl/process"
)

// controlLoop 监听控制文件并执行命令（守护进程模式）。
// 支持的命令：shutdown / stop-all / start <name> / stop <name> / restart <name> / status。
func controlLoop(controlPath string, pm *process.ProcessManager, autoRestarter *process.AutoRestarter,
	sw *StatusWriter, shutdownCh chan<- string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		data, err := os.ReadFile(controlPath)
		if err != nil {
			continue
		}
		// 先删除再执行，避免同一命令被重复执行
		_ = os.Remove(controlPath)
		command := strings.TrimSpace(string(data))
		if command == "" {
			continue
		}
		slog.Info("收到控制命令: " + command)

		parts := strings.SplitN(command, " ", 2)
		cmd := strings.ToLower(parts[0])
		arg := ""
		if len(parts) > 1 {
			arg = strings.TrimSpace(parts[1])
		}

		switch cmd {
		case "shutdown":
			shutdownCh <- "控制文件"
			return
		case "stop-all":
			pm.StopAll()
		case "start":
			if arg != "" {
				pm.StartProcess(arg)
			}
		case "stop":
			if arg != "" {
				pm.StopProcess(arg)
			}
		case "restart":
			if arg != "" {
				pm.RestartProcess(arg)
			}
		case "status":
			sw.WriteNow()
		default:
			slog.Warn("忽略未知控制命令: " + command)
		}
	}
}
