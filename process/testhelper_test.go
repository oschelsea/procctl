package process

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"
)

// TestHelperProcess 不是真正的测试，而是被其他测试当作子进程调用的辅助入口。
// 通过环境变量 GO_HELPER_PROCESS=1 激活，GO_HELPER_ACTION 控制行为。
// 参考 Go 标准库 os/exec 的测试技巧。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_HELPER_PROCESS") != "1" {
		return
	}

	action := os.Getenv("GO_HELPER_ACTION")
	switch action {
	case "sleep":
		// 长时间运行（用于启停测试）
		duration := 300 * time.Second
		if v := os.Getenv("GO_HELPER_DURATION"); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				duration = d
			}
		}
		time.Sleep(duration)
		os.Exit(0)

	case "delay_exit":
		// 延迟后退出（用于测试启动后短时间内退出的场景）
		delay := 200 * time.Millisecond
		if v := os.Getenv("GO_HELPER_DELAY"); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				delay = d
			}
		}
		exitCode := 0
		if v := os.Getenv("GO_HELPER_EXIT_CODE"); v != "" {
			if c, err := strconv.Atoi(v); err == nil {
				exitCode = c
			}
		}
		time.Sleep(delay)
		os.Exit(exitCode)

	case "exit_now":
		// 立即退出（用于立即退出测试）
		exitCode := 0
		if v := os.Getenv("GO_HELPER_EXIT_CODE"); v != "" {
			if c, err := strconv.Atoi(v); err == nil {
				exitCode = c
			}
		}
		os.Exit(exitCode)

	case "spawn_child":
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		cmd.Env = mergeEnvironment(map[string]string{
			"GO_HELPER_PROCESS":  "1",
			"GO_HELPER_ACTION":   "sleep",
			"GO_HELPER_DURATION": "300s",
		})
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		if path := os.Getenv("GO_HELPER_CHILD_PID_FILE"); path != "" {
			_ = os.WriteFile(path, []byte(strconv.Itoa(cmd.Process.Pid)), 0644)
		}
		_ = cmd.Wait()
		os.Exit(0)

	default:
		fmt.Fprintf(os.Stderr, "unknown GO_HELPER_ACTION: %s\n", action)
		os.Exit(2)
	}
}

// helperExe 返回当前测试二进制的路径（用作子进程命令）。
func helperExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal("cannot locate test executable:", err)
	}
	return exe
}
