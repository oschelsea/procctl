package process

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"procctl/config"
)

type ioReport struct {
	Args  []string `json:"args"`
	Dir   string   `json:"dir"`
	Value string   `json:"value"`
	Path  string   `json:"path"`
}

// TestIOHelperProcess 不是测试，而是作为子进程运行的辅助入口（与 TestHelperProcess 相同的技巧）：
//   - dump：把收到的参数、工作目录与环境变量写入报告文件，并向标准输出/错误各写一行；
//   - listen：监听本机端口，把端口号写入报告文件后长驻；
//   - stop：终止报告文件所记录的进程，充当 shutdown.command。
func TestIOHelperProcess(t *testing.T) {
	report := os.Getenv("GO_IO_REPORT")
	action := os.Getenv("GO_IO_HELPER")
	if args := flag.Args(); action != "" && len(args) == 2 && args[0] == "stop-pid" {
		action = "stop"
	}
	switch action {
	case "":
		return
	case "dump":
		dir, _ := os.Getwd()
		data, _ := json.Marshal(ioReport{Args: flag.Args(), Dir: dir, Value: os.Getenv("GO_IO_VALUE"), Path: os.Getenv("PATH")})
		_ = os.WriteFile(report, data, 0644)
		fmt.Fprintln(os.Stdout, "stdout line")
		fmt.Fprintln(os.Stderr, "stderr line")
		code, _ := strconv.Atoi(os.Getenv("GO_IO_EXIT"))
		os.Exit(code)
	case "listen":
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			os.Exit(3)
		}
		// 先写临时文件再改名，读取方不会读到半截内容。
		_ = os.WriteFile(report+".tmp", []byte(strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)), 0644)
		_ = os.Rename(report+".tmp", report)
		time.Sleep(300 * time.Second)
		os.Exit(0)
	case "stop":
		pid, _ := strconv.Atoi(flag.Args()[1])
		if pid > 0 {
			forceKillProcess(pid)
		}
		os.Exit(0)
	}
	os.Exit(2)
}

// ioSpec 返回运行 TestIOHelperProcess 的进程配置，以及它写报告的文件。
func ioSpec(t *testing.T, action string, args ...string) (config.ProcessSpec, string) {
	t.Helper()
	dir := t.TempDir()
	report := filepath.Join(dir, "report")
	spec := fakeSpec("io-" + action)
	spec.Exec = config.ExecSpec{
		Command: helperExe(t), Args: append([]string{"-test.run=^TestIOHelperProcess$", "--"}, args...), WorkingDir: dir,
		Environment: map[string]string{"GO_IO_HELPER": action, "GO_IO_REPORT": report},
	}
	return spec, report
}

func startIO(t *testing.T, spec config.ProcessSpec) *ProcessHandle {
	t.Helper()
	handle, err := NewOSProcessRunner().Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !handleExited(handle) {
			forceKillProcess(handle.PID)
		}
		waitLeftoverExit(handle, 5*time.Second)
	})
	return handle
}

// startListener 启动监听本机端口的辅助进程，返回其监听地址。
func startListener(t *testing.T) (config.ProcessSpec, *ProcessHandle, string) {
	t.Helper()
	spec, report := ioSpec(t, "listen")
	handle := startIO(t, spec)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(report); err == nil {
			return spec, handle, "127.0.0.1:" + string(data)
		}
	}
	t.Fatal("listener did not report its port")
	return spec, nil, ""
}
