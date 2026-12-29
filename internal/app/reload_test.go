package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"procctl/internal/localrpc"
	"procctl/model"
	"procctl/process"
)

// reloadTestProcess 配置文件中的一个进程：revision 写进环境变量，改它就等于改了这个进程的配置。
type reloadTestProcess struct {
	name         string
	revision     string
	dependencies []string
}

// writeReloadConfig 把进程清单写成真实的 YAML 配置文件，受管进程是测试二进制自身（长驻的辅助进程）。
func writeReloadConfig(t *testing.T, path string, processes ...reloadTestProcess) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "''") + "'" }
	var builder strings.Builder
	builder.WriteString("version: 2\nprocesses:\n")
	for _, item := range processes {
		fmt.Fprintf(&builder, "  - name: %s\n", item.name)
		if len(item.dependencies) > 0 {
			fmt.Fprintf(&builder, "    dependencies: [%s]\n", strings.Join(item.dependencies, ", "))
		}
		fmt.Fprintf(&builder, "    exec:\n      command: %s\n", quote(executable))
		builder.WriteString("      args: ['-test.run=TestStartupHelperProcess']\n")
		fmt.Fprintf(&builder, "      workingDirectory: %s\n", quote(filepath.Dir(path)))
		builder.WriteString("      environment:\n        GO_APP_STARTUP_HELPER: '1'\n")
		fmt.Fprintf(&builder, "        REVISION: %s\n", quote(item.revision))
		builder.WriteString("    restart:\n      policy: never\n    health:\n      type: disabled\n    shutdown:\n      timeout: 200ms\n")
	}
	if err := os.WriteFile(path, []byte(builder.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func runningPids(t *testing.T, rt *ControllerRuntime) map[string]int {
	t.Helper()
	pids := map[string]int{}
	for _, snapshot := range rt.controller.Snapshots() {
		if snapshot.Phase != process.PhaseRunning || snapshot.PID <= 0 {
			t.Fatalf("process %s is not running: %+v", snapshot.Name, snapshot)
		}
		pids[snapshot.Name] = snapshot.PID
	}
	return pids
}

func sortedNames(pids map[string]int) string {
	names := make([]string, 0, len(pids))
	for name := range pids {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func waitProcessGone(pid int) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if !model.IsPidAlive(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return !model.IsPidAlive(pid)
}

// 走完整条链路：改配置文件 → RPC reload → 控制器只处理有变化的进程。
// 配置文件有问题（校验不过、语法错误、文件不见了）时整体拒绝，运行中的进程不受影响。
func TestRPCReloadAppliesConfigFileChanges(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	writeReloadConfig(t, configPath,
		reloadTestProcess{name: "alpha", revision: "1"},
		reloadTestProcess{name: "beta", revision: "1"},
		reloadTestProcess{name: "gamma", revision: "1"},
	)
	rt, err := NewControllerRuntime(configPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.DoShutdown)
	rt.StartProcesses()
	before := runningPids(t, rt)
	if names := sortedNames(before); names != "alpha,beta,gamma" {
		t.Fatalf("processes after start = %s", names)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	writeReloadConfig(t, configPath,
		reloadTestProcess{name: "alpha", revision: "1"},
		reloadTestProcess{name: "beta", revision: "2"},
		reloadTestProcess{name: "delta", revision: "1", dependencies: []string{"beta"}},
	)
	response := rt.handleRPC(ctx, localrpc.Request{Method: "reload"})
	if !response.OK || response.Error != "" {
		t.Fatalf("reload failed: %+v", response)
	}
	results := map[string]localrpc.Result{}
	for _, result := range response.Results {
		results[result.Name] = result
	}
	want := map[string]localrpc.Result{
		"alpha": {Name: "alpha", Action: string(process.ReloadUnchanged)},
		"beta":  {Name: "beta", Action: string(process.ReloadChanged), Started: true},
		"gamma": {Name: "gamma", Action: string(process.ReloadRemoved)},
		"delta": {Name: "delta", Action: string(process.ReloadAdded), Started: true},
	}
	if len(results) != len(want) {
		t.Fatalf("reload results = %+v", response.Results)
	}
	for name, expected := range want {
		if results[name] != expected {
			t.Errorf("reload result for %s = %+v, want %+v", name, results[name], expected)
		}
	}
	after := runningPids(t, rt)
	if names := sortedNames(after); names != "alpha,beta,delta" {
		t.Fatalf("processes after reload = %s", names)
	}
	if after["alpha"] != before["alpha"] {
		t.Errorf("unchanged process was restarted: pid %d -> %d", before["alpha"], after["alpha"])
	}
	if after["beta"] == before["beta"] {
		t.Error("changed process kept its old instance")
	}
	for _, name := range []string{"beta", "gamma"} {
		if !waitProcessGone(before[name]) {
			t.Errorf("old instance of %s (pid %d) is still running", name, before[name])
		}
	}
	// 状态查询与状态文件随之反映新的进程集合。
	status := rt.handleRPC(ctx, localrpc.Request{Method: "status"})
	if status.Status == nil || len(status.Status.Processes) != 3 {
		t.Fatalf("status after reload = %+v", status.Status)
	}

	invalid := map[string]func(){
		"依赖不存在的进程": func() {
			writeReloadConfig(t, configPath,
				reloadTestProcess{name: "alpha", revision: "9", dependencies: []string{"ghost"}},
				reloadTestProcess{name: "beta", revision: "9"},
			)
		},
		"语法错误": func() {
			if err := os.WriteFile(configPath, []byte("version: 2\nprocesses: [\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"文件被删除": func() {
			if err := os.Remove(configPath); err != nil {
				t.Fatal(err)
			}
		},
	}
	for _, label := range []string{"依赖不存在的进程", "语法错误", "文件被删除"} {
		invalid[label]()
		rejected := rt.handleRPC(ctx, localrpc.Request{Method: "reload"})
		if rejected.OK || rejected.Error == "" || len(rejected.Results) != 0 {
			t.Fatalf("%s: reload should be rejected as a whole: %+v", label, rejected)
		}
		still := runningPids(t, rt)
		if sortedNames(still) != "alpha,beta,delta" {
			t.Fatalf("%s: process set changed after a rejected reload: %s", label, sortedNames(still))
		}
		for name, pid := range after {
			if still[name] != pid {
				t.Errorf("%s: process %s was restarted by a rejected reload", label, name)
			}
		}
	}
}

func TestRPCReloadRefusedDuringShutdown(t *testing.T) {
	rt, pid := newRunningTestRuntime(t, "service")
	rt.controller.BeginShutdown()
	response := rt.handleRPC(context.Background(), localrpc.Request{Method: "reload"})
	if response.OK || response.Error == "" {
		t.Fatalf("reload during shutdown = %+v", response)
	}
	if !model.IsPidAlive(pid) {
		t.Fatal("refused reload stopped the managed process")
	}
}

// 重载轮到执行之前调用方的预算已经用完（另一个启停操作占着操作门），或者关闭流程已经开始：
// 整体拒绝，一个进程都不动；日志说明被拒绝。之后照常可以重载。
func TestReloadRejectedByControllerChangesNothing(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "processes.yml")
	writeReloadConfig(t, configPath, reloadTestProcess{name: "alpha", revision: "1"}, reloadTestProcess{name: "beta", revision: "1"})
	rt, err := NewControllerRuntime(configPath, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.DoShutdown)
	rt.StartProcesses()
	before := runningPids(t, rt)
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(previous)

	writeReloadConfig(t, configPath, reloadTestProcess{name: "alpha", revision: "2"}, reloadTestProcess{name: "gamma", revision: "1"})
	release := rt.controller.Reserve()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	response := rt.handleRPC(ctx, localrpc.Request{Method: "reload"})
	cancel()
	release()
	if response.OK || response.Error == "" || len(response.Results) != 0 {
		t.Fatalf("reload while another operation holds the gate = %+v", response)
	}
	if !strings.Contains(logged.String(), "重载配置被拒绝，未做任何变更") {
		t.Errorf("rejection was not logged:\n%s", logged.String())
	}
	after := runningPids(t, rt)
	if sortedNames(after) != "alpha,beta" || after["alpha"] != before["alpha"] || after["beta"] != before["beta"] {
		t.Fatalf("a rejected reload touched the processes: before %v, after %v", before, after)
	}

	// 被拒绝的重载没有留下半生效的配置：再次重载按文件的当前内容完整生效。
	ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if response := rt.handleRPC(ctx, localrpc.Request{Method: "reload"}); !response.OK {
		t.Fatalf("reload after the rejection = %+v", response)
	}
	final := runningPids(t, rt)
	if sortedNames(final) != "alpha,gamma" || final["alpha"] == before["alpha"] {
		t.Fatalf("processes after the second reload = %v (before %v)", final, before)
	}
	if !waitProcessGone(before["beta"]) {
		t.Error("the removed process is still running")
	}

	// 关闭开始后直接调用 Reload（不经过 RPC 层的检查）同样被控制器拒绝。
	rt.controller.BeginShutdown()
	if results, err := rt.Reload(ctx); err == nil || results != nil || !strings.Contains(err.Error(), "正在关闭") {
		t.Errorf("reload during shutdown = %+v, %v", results, err)
	}
}
