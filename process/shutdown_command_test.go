package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

// 本文件验证 shutdown.command 的登记：控制器在命令结束之前被强制终止时，命令会继续运行，
// 下一次清理必须先终止它，否则它可能把关闭请求发给随后启动的新实例。

// hangingShutdownSpec 返回关闭命令长驻不退、并会再启动一个子进程的配置（关闭脚本调用 curl 的情形），以及子进程的 PID 文件。
func hangingShutdownSpec(t *testing.T, name string) (config.ProcessSpec, string) {
	t.Helper()
	spec, pidFile := orphanSpec(t, name)
	spec.Exec.Environment["GO_HELPER_ACTION"] = "spawn_child"
	spec.Shutdown = config.ShutdownSpec{Command: spec.Exec.Command, Args: spec.Exec.Args, Timeout: 30 * time.Second}
	return spec, pidFile
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitLimit); !condition(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestRunningShutdownCommandIsRecorded(t *testing.T) {
	spec, _ := hangingShutdownSpec(t, "web")
	path := filepath.Join(t.TempDir(), "pids.json")
	registry := NewPidRegistry(path)
	registry.Record("web", 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan bool, 1)
	go func() { finished <- runShutdownCommand(ctx, spec, registry) }()

	// 从文件读取：控制器被强制终止后留下的只有它。
	var survivors []string
	waitFor(t, "the command to be recorded", func() bool {
		survivors = NewPidRegistry(path).Survivors()
		return len(survivors) == 1
	})
	if !strings.HasPrefix(survivors[0], "web 的 shutdown.command(PID ") {
		t.Errorf("survivors = %v", survivors)
	}
	if _, ok := registry.Get("web"); !ok {
		t.Error("the record of the instance was replaced")
	}
	registry.Remove("web") // 实例可能先于命令退出，两者的登记互不影响
	if got := registry.Survivors(); !slices.Equal(got, survivors) {
		t.Errorf("survivors after removing the instance = %v", got)
	}
	cancel()
	<-finished
	if records := NewPidRegistry(path).All(); len(records) != 0 {
		t.Errorf("records after the command ended = %+v", records)
	}
}

func TestCleanupTerminatesUnfinishedShutdownCommand(t *testing.T) {
	spec, pidFile := hangingShutdownSpec(t, "web")
	path := filepath.Join(t.TempDir(), "pids.json")
	command := exec.Command(spec.Shutdown.Command, spec.Shutdown.Args...)
	command.Env = mergeEnvironment(spec.Exec.Environment)
	prepareHelperCommand(command)
	requireNoError(t, command.Start())
	go func() { _ = command.Wait() }()
	var child treeMember
	waitFor(t, "the child of the command", func() bool {
		data, _ := os.ReadFile(pidFile)
		pid, _ := strconv.Atoi(string(data))
		child = newTreeMember(pid)
		return child.createTime > 0
	})
	t.Cleanup(func() { forceKillProcess(command.Process.Pid); forceKillProcess(child.pid) })
	root := newTreeMember(command.Process.Pid)
	NewPidRegistry(path).RecordShutdownCommand("web", root.pid)

	// PID 相同而创建时间不同的是另一个进程：只移除登记。
	reused := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	reused.records[shutdownCommandKey("web")] = PidRecord{Name: "web", Pid: root.pid, CreateTime: root.createTime - 5000, ShutdownCommand: true}
	NewProcessCleaner(reused).CleanupSpecs(nil)
	if !root.alive() || len(reused.All()) != 0 {
		t.Fatalf("reused PID: command alive = %v, records = %+v", root.alive(), reused.All())
	}

	// 进程仍在配置中、已从配置中删除，处理都一样；这里取后者。
	registry := NewPidRegistry(path)
	NewProcessCleaner(registry).CleanupSpecs(nil)
	if root.alive() || child.alive() {
		t.Errorf("command alive = %v, its child alive = %v", root.alive(), child.alive())
	}
	if records := NewPidRegistry(path).All(); len(records) != 0 {
		t.Errorf("records = %+v", records)
	}
}

func TestShutdownCommandRecordEdgeCases(t *testing.T) {
	var missing *PidRegistry
	missing.RecordShutdownCommand("web", 1)
	missing.RemoveShutdownCommand("web", 1)

	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	registry.RecordShutdownCommand("web", 0) // 登记之前就已结束
	if records := registry.All(); len(records) != 0 {
		t.Errorf("records = %+v", records)
	}
	registry.records[shutdownCommandKey("web")] = PidRecord{Name: "web", Pid: 42, CreateTime: 1, ShutdownCommand: true}
	registry.RemoveShutdownCommand("web", 41) // 属于后一次执行的登记
	if records := registry.All(); len(records) != 1 {
		t.Errorf("records = %+v", records)
	}
}
