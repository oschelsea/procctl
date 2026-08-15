package process

import (
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/config"
	"procctl/model"
)

// quickExitCommand 返回一个立即以指定退出码退出的命令。
func quickExitCommand(exitCode string) (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", "exit", exitCode}
	}
	return "sh", []string{"-c", "exit " + exitCode}
}

func newTestManager(t *testing.T, cfg *config.ProcessConfig) *ProcessManager {
	t.Helper()
	cfg.ApplyDefaults()
	pm := NewProcessManager()
	pm.Initialize([]*config.ProcessConfig{cfg})
	return pm
}

// TestNormalExitMarksStopped 验证退出码 0 视为正常退出（STOPPED，不触发自动重启），
// 且状态在 StartProcess 返回时已同步确定。
func TestNormalExitMarksStopped(t *testing.T) {
	cmd, args := quickExitCommand("0")
	cfg := &config.ProcessConfig{Name: "exit0", Command: cmd, Args: args}
	pm := newTestManager(t, cfg)

	if pm.StartProcess("exit0") {
		t.Fatal("expected StartProcess to return false for immediately-exiting process")
	}
	if got := pm.GetProcess("exit0").GetStatus(); got != model.Stopped {
		t.Fatalf("status = %s, want STOPPED", got)
	}
}

// TestAbnormalExitMarksCrashed 验证非零退出码视为崩溃（CRASHED），
// 且状态在 StartProcess 返回时已同步确定（供自动重启计数判断）。
func TestAbnormalExitMarksCrashed(t *testing.T) {
	cmd, args := quickExitCommand("1")
	cfg := &config.ProcessConfig{Name: "exit1", Command: cmd, Args: args}
	pm := newTestManager(t, cfg)

	pm.StartProcess("exit1")
	if got := pm.GetProcess("exit1").GetStatus(); got != model.Crashed {
		t.Fatalf("status = %s, want CRASHED", got)
	}
}

// TestStartWithInvalidCommandMarksCrashed 验证命令始终无效（无法拉起）时也标记为崩溃，
// 使重启次数保护能够生效。
func TestStartWithInvalidCommandMarksCrashed(t *testing.T) {
	cfg := &config.ProcessConfig{Name: "bad-cmd", Command: "definitely-not-exist-procctl-test.exe"}
	pm := newTestManager(t, cfg)

	if pm.StartProcess("bad-cmd") {
		t.Fatal("expected StartProcess to fail for invalid command")
	}
	if got := pm.GetProcess("bad-cmd").GetStatus(); got != model.Crashed {
		t.Fatalf("status = %s, want CRASHED", got)
	}
}

// TestRestartOnNormalExitMarksCrashed 验证 restartOnNormalExit=true 时退出码 0 也视为崩溃。
func TestRestartOnNormalExitMarksCrashed(t *testing.T) {
	cmd, args := quickExitCommand("0")
	restartOnNormalExit := true
	cfg := &config.ProcessConfig{Name: "exit0r", Command: cmd, Args: args, RestartOnNormalExit: &restartOnNormalExit}
	pm := newTestManager(t, cfg)

	pm.StartProcess("exit0r")
	if got := pm.GetProcess("exit0r").GetStatus(); got != model.Crashed {
		t.Fatalf("status = %s, want CRASHED", got)
	}
}

// TestStopCrashedProcess 验证显式停止崩溃进程后状态为 STOPPED 且不会被自动重启视角视为崩溃。
func TestStopCrashedProcess(t *testing.T) {
	cmd, args := quickExitCommand("1")
	cfg := &config.ProcessConfig{Name: "exit1", Command: cmd, Args: args}
	pm := newTestManager(t, cfg)

	pm.StartProcess("exit1")
	p := pm.GetProcess("exit1")
	if p.GetStatus() != model.Crashed {
		t.Fatalf("status = %s, want CRASHED", p.GetStatus())
	}

	if !pm.StopProcess("exit1") {
		t.Fatal("failed to stop crashed process")
	}
	if p.GetStatus() != model.Stopped {
		t.Fatalf("status = %s, want STOPPED after stopping crashed process", p.GetStatus())
	}
}

// TestPidRegistryRoundTrip 验证 PID 注册表的记录、读取、删除与持久化。
func TestPidRegistryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	r := NewPidRegistry(path)
	r.Record("a", 1234)
	r.Record("b", 5678)

	if rec, ok := r.Get("a"); !ok || rec.Pid != 1234 || rec.Name != "a" {
		t.Fatalf("Get(a) = %+v, %v", rec, ok)
	}
	if all := r.All(); len(all) != 2 {
		t.Fatalf("All() len = %d, want 2", len(all))
	}

	// 重新从磁盘加载
	r2 := NewPidRegistry(path)
	if _, ok := r2.Get("b"); !ok {
		t.Fatal("record b should survive reload")
	}

	r2.Remove("b")
	r3 := NewPidRegistry(path)
	if _, ok := r3.Get("b"); ok {
		t.Fatal("record b should be removed after reload")
	}
	if _, ok := r3.Get("a"); !ok {
		t.Fatal("record a should still exist")
	}
}

// TestStopIndirectLaunchKillsTree 验证停止 cmd /c、sh -c 这类间接启动的进程时，
// 包装器下面的真实目标进程也会一并被终止。
func TestStopIndirectLaunchKillsTree(t *testing.T) {
	var command string
	var args []string
	var nameKeyword, cmdlineKeyword string
	if runtime.GOOS == "windows" {
		command = "cmd"
		args = []string{"/c", "ping", "-t", "127.0.0.1"}
		nameKeyword = "ping"
		cmdlineKeyword = "127.0.0.1"
	} else {
		command = "sh"
		args = []string{"-c", "sleep 300"}
		nameKeyword = "sleep"
		cmdlineKeyword = "300"
	}

	cfg := &config.ProcessConfig{Name: "tree-proc", Command: command, Args: args}
	pm := newTestManager(t, cfg)

	if !pm.StartProcess("tree-proc") {
		t.Fatal("failed to start indirect process")
	}

	deadline := time.Now().Add(5 * time.Second)
	for !processExists(nameKeyword, cmdlineKeyword) {
		if time.Now().After(deadline) {
			t.Fatalf("target process (%s) not found after start", nameKeyword)
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !pm.StopProcess("tree-proc") {
		t.Fatal("failed to stop indirect process")
	}

	deadline = time.Now().Add(8 * time.Second)
	for processExists(nameKeyword, cmdlineKeyword) {
		if time.Now().After(deadline) {
			t.Fatal("target process still alive after stop")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// processExists 判断是否存在名称与命令行均匹配的进程。
func processExists(nameKeyword, cmdlineKeyword string) bool {
	procs, err := gopsprocess.Processes()
	if err != nil {
		return false
	}
	for _, proc := range procs {
		name, err := proc.Name()
		if err != nil || !strings.Contains(strings.ToLower(name), nameKeyword) {
			continue
		}
		cmdline, err := proc.Cmdline()
		if err != nil {
			continue
		}
		if strings.Contains(cmdline, cmdlineKeyword) {
			return true
		}
	}
	return false
}

// TestCleanupSkipsUnknownPortProcessByDefault 验证端口检测有效，
// 且默认（未配置 cleanupByPort）时不会杀掉占用端口的未知进程。
func TestCleanupSkipsUnknownPortProcessByDefault(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port

	cfg := &config.ProcessConfig{Name: "port-proc", Command: "dummy", HealthCheckPort: port}
	pm := newTestManager(t, cfg)
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	cleaner := NewProcessCleaner(registry)

	pids := cleaner.findProcessesByPort(port)
	found := false
	for _, pid := range pids {
		if pid == os.Getpid() {
			found = true
			break
		}
	}
	if !found {
		t.Skipf("当前环境无法将端口连接映射到 PID，跳过: %v", pids)
	}

	// 默认不按端口杀进程，清理后当前进程必须仍然存活
	cleaner.CleanupOrphanedProcesses(pm)
	if !model.IsPidAlive(os.Getpid()) {
		t.Fatal("unknown port process should not be killed without cleanupByPort")
	}
}
