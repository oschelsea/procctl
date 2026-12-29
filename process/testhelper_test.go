package process

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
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

	// 作为 shutdown.command 运行时，环境变量与受管进程完全相同，只能靠 "--" 之后的参数区分：
	// stop-reported-child <子进程 PID 文件> <标记文件> —— 模拟"通知服务退出"的关闭命令。
	if args := flag.Args(); len(args) == 3 && args[0] == "stop-reported-child" {
		if data, err := os.ReadFile(args[1]); err == nil {
			if pid, err := strconv.Atoi(string(data)); err == nil && pid > 0 {
				forceKillProcess(pid)
			}
		}
		_ = os.WriteFile(args[2], []byte("done"), 0644)
		os.Exit(0)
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

	case "term_delay":
		// 捕获 SIGTERM 后延迟一段时间再正常退出（用于验证优雅停止窗口）
		delay := 200 * time.Millisecond
		if v := os.Getenv("GO_HELPER_DELAY"); v != "" {
			if d, err := time.ParseDuration(v); err == nil {
				delay = d
			}
		}
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGTERM)
		markHelperReady()
		<-sigCh
		time.Sleep(delay)
		os.Exit(0)

	case "term_ignore":
		// 忽略 SIGTERM（用于验证优雅窗口用尽后的强制终止）
		signal.Ignore(syscall.SIGTERM)
		markHelperReady()
		time.Sleep(300 * time.Second)
		os.Exit(0)

	case "outlive_parent":
		// 忽略 SIGTERM，父进程退出后再花 GO_HELPER_DELAY 收尾，写下标记文件后自行退出。
		signal.Ignore(syscall.SIGTERM)
		parent := newTreeMember(os.Getppid())
		delay, _ := time.ParseDuration(os.Getenv("GO_HELPER_DELAY"))
		for parent.alive() {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(delay)
		_ = os.WriteFile(os.Getenv("GO_HELPER_MARKER_FILE"), []byte("done"), 0644)
		os.Exit(0)

	case "spawn_child":
		childAction := os.Getenv("GO_HELPER_CHILD_ACTION")
		if childAction == "" {
			childAction = "sleep"
		}
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		cmd.Env = mergeEnvironment(map[string]string{
			"GO_HELPER_PROCESS":  "1",
			"GO_HELPER_ACTION":   childAction,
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

	case "spawn_inherit_exit":
		// 启动一个继承本进程标准输出/错误句柄的长驻子进程后立即退出
		// （模拟启动脚本拉起后台服务后自身结束）。
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		cmd.Env = mergeEnvironment(map[string]string{
			"GO_HELPER_PROCESS":  "1",
			"GO_HELPER_ACTION":   "sleep",
			"GO_HELPER_DURATION": "300s",
		})
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		if path := os.Getenv("GO_HELPER_CHILD_PID_FILE"); path != "" {
			_ = os.WriteFile(path, []byte(strconv.Itoa(cmd.Process.Pid)), 0644)
		}
		os.Exit(0)

	case "spawn_orphan_exit":
		// 启动一个长驻子进程后以 GO_HELPER_EXIT_CODE 退出（模拟主进程崩溃或启动脚本结束，子进程残留）。
		// 设置了 GO_HELPER_MARKER_FILE 且该文件已存在时不再重复，而是直接长驻：模拟重启后恢复正常的实例。
		// GO_HELPER_DELAY 是拉起子进程之前的等待。
		if delay, err := time.ParseDuration(os.Getenv("GO_HELPER_DELAY")); err == nil {
			time.Sleep(delay)
		}
		if marker := os.Getenv("GO_HELPER_MARKER_FILE"); marker != "" {
			if _, err := os.Stat(marker); err == nil {
				time.Sleep(300 * time.Second)
				os.Exit(0)
			}
			_ = os.WriteFile(marker, []byte("done"), 0644)
		}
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
		exitCode := 1
		if v := os.Getenv("GO_HELPER_EXIT_CODE"); v != "" {
			if c, err := strconv.Atoi(v); err == nil {
				exitCode = c
			}
		}
		os.Exit(exitCode)

	case "spawn_launcher_exit":
		// 拉起一个启动器后立即退出；启动器过 GO_HELPER_DELAY 才拉起真正的服务，随后自己也退出。
		cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcess")
		cmd.Env = mergeEnvironment(map[string]string{"GO_HELPER_ACTION": "spawn_orphan_exit"})
		if err := cmd.Start(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(3)
		}
		os.Exit(0)

	default:
		fmt.Fprintf(os.Stderr, "unknown GO_HELPER_ACTION: %s\n", action)
		os.Exit(2)
	}
}

// markHelperReady 在辅助进程完成信号处理设置后写入就绪文件，
// 让测试在发送信号前确认处理器已安装。
func markHelperReady() {
	if path := os.Getenv("GO_HELPER_READY_FILE"); path != "" {
		_ = os.WriteFile(path, []byte("ready"), 0644)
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
