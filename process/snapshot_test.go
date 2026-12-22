package process

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/config"
	"procctl/model"
)

// startMarkedHelper 用指定的可执行文件启动一个命令行中带有 marker 的长驻辅助进程。
func startMarkedHelper(t *testing.T, exe, marker string) *ProcessHandle {
	t.Helper()
	spec := supervisorTestSpec(t, "marked-"+marker, "sleep")
	spec.Exec.Command = exe
	spec.Exec.Args = append(spec.Exec.Args, marker)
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

// copyHelperExe 把测试二进制复制为另一个文件，得到“内容相同但不是控制器自身可执行文件”的程序。
func copyHelperExe(t *testing.T) string {
	t.Helper()
	source, err := os.Open(helperExe(t))
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	name := "managed-app"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	target, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(target, source); err != nil {
		target.Close()
		t.Fatal(err)
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func containsPid(pids []int, pid int) bool {
	for _, candidate := range pids {
		if candidate == pid {
			return true
		}
	}
	return false
}

// 关键字取自产品目录名时会匹配到其他 procctl 进程（例如正在等待启动结果的 `procctl start`）。
// 与控制器运行同一个可执行文件的进程不是受管实例，不能被当作遗留进程；其他程序照常匹配。
func TestKeywordMatchSkipsProcessesRunningControllerExecutable(t *testing.T) {
	marker := fmt.Sprintf("procctl-keyword-marker-%d", os.Getpid())
	sameExe := startMarkedHelper(t, helperExe(t), marker)
	otherExe := startMarkedHelper(t, copyHelperExe(t), marker)

	pids := NewProcessCleaner(nil).findProcessesByKeywords([]string{marker})
	if containsPid(pids, sameExe.PID) {
		t.Fatalf("process running the controller's own executable matched the keyword: %v", pids)
	}
	if !containsPid(pids, otherExe.PID) {
		t.Fatalf("unrelated process with matching command line was not found: pids=%v want %d", pids, otherExe.PID)
	}
}

// 控制器的祖先进程（启动脚本、调用它的 shell 等）即使命令行匹配关键字也不能被清理。
func TestKeywordMatchSkipsControllerAncestors(t *testing.T) {
	ppid := os.Getppid()
	if ppid <= 0 || !model.IsPidAlive(ppid) {
		t.Skip("当前环境无法确定存活的父进程")
	}
	related := controllerRelatedPids()
	if related[os.Getpid()] == "" {
		t.Fatalf("controller itself missing from related PIDs: %v", related)
	}
	if related[ppid] == "" {
		t.Fatalf("parent process %d missing from related PIDs: %v", ppid, related)
	}

	parent, err := gopsprocess.NewProcess(int32(ppid))
	if err != nil {
		t.Skipf("无法读取父进程信息: %v", err)
	}
	cmdline, err := parent.Cmdline()
	if err != nil || cmdline == "" {
		t.Skipf("无法读取父进程命令行: %v", err)
	}
	if pids := NewProcessCleaner(nil).findProcessesByKeywords([]string{cmdline}); containsPid(pids, ppid) {
		t.Fatalf("parent process %d matched a keyword taken from its own command line: %v", ppid, pids)
	}
}

// countSystemEnumerations 把系统枚举入口替换为计数桩（不返回任何进程，避免测试期间真的清理进程）。
func countSystemEnumerations(t *testing.T) (processCalls, listenerCalls *atomic.Int32) {
	t.Helper()
	processCalls, listenerCalls = new(atomic.Int32), new(atomic.Int32)
	originalProcesses, originalListeners := listProcessEntries, listTCPListeners
	listProcessEntries = func() []processEntry {
		processCalls.Add(1)
		return nil
	}
	listTCPListeners = func() map[int][]int {
		listenerCalls.Add(1)
		return nil
	}
	t.Cleanup(func() {
		listProcessEntries, listTCPListeners = originalProcesses, originalListeners
	})
	return processCalls, listenerCalls
}

// 启动清理时，进程列表与 TCP 监听表不随进程配置数量重复枚举。
func TestCleanupSpecsEnumeratesSystemOnce(t *testing.T) {
	processCalls, listenerCalls := countSystemEnumerations(t)
	specs := make([]config.ProcessSpec, 0, 8)
	for i := 0; i < 8; i++ {
		specs = append(specs, config.ProcessSpec{
			Name:     fmt.Sprintf("svc-%d", i),
			Enabled:  true,
			Health:   config.HealthSpec{Type: config.HealthTCP, Address: fmt.Sprintf("127.0.0.1:%d", 20000+i)},
			Cleanup:  config.CleanupSpec{CommandLineKeywords: []string{fmt.Sprintf("keyword-%d", i)}, ByPort: true},
			Shutdown: config.ShutdownSpec{Timeout: 50 * time.Millisecond},
		})
	}
	NewProcessCleaner(nil).CleanupSpecs(specs)
	if got := processCalls.Load(); got != 1 {
		t.Fatalf("process list enumerated %d times for %d specs, want 1", got, len(specs))
	}
	if got := listenerCalls.Load(); got != 1 {
		t.Fatalf("TCP listeners enumerated %d times for %d specs, want 1", got, len(specs))
	}
}

// 没有任何配置需要关键字或端口匹配时，不做系统枚举。
func TestCleanupSpecsSkipsEnumerationWhenNotNeeded(t *testing.T) {
	processCalls, listenerCalls := countSystemEnumerations(t)
	NewProcessCleaner(nil).CleanupSpecs([]config.ProcessSpec{
		{Name: "plain-a", Enabled: true, Health: config.HealthSpec{Type: config.HealthDisabled}},
		{Name: "plain-b", Enabled: true, Health: config.HealthSpec{Type: config.HealthDisabled},
			Cleanup: config.CleanupSpec{CommandLineKeywords: []string{" "}}},
	})
	if processCalls.Load() != 0 || listenerCalls.Load() != 0 {
		t.Fatalf("system enumerated without need: processes=%d listeners=%d", processCalls.Load(), listenerCalls.Load())
	}
}
