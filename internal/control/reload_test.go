package control

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/process"
)

// reloadingController 启动一个假的控制器：status 报告它使用的配置文件，reload 返回给定响应。
func reloadingController(t *testing.T, configFile string, reload localrpc.Response) (string, *fakeController) {
	t.Helper()
	return startFakeController(t, func(request localrpc.Request) localrpc.Response {
		switch request.Method {
		case "status":
			return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{State: "RUNNING", ConfigFile: configFile}}
		case "reload":
			return reload
		default:
			return localrpc.ErrorResponse(fmt.Errorf("unexpected method %s", request.Method))
		}
	})
}

func reloadRequests(fake *fakeController) int {
	count := 0
	for _, request := range fake.received() {
		if request.Method == "reload" {
			count++
		}
	}
	return count
}

func TestReloadOperationReportsEachProcess(t *testing.T) {
	configFile := filepath.Join(t.TempDir(), "processes.yml")
	dir, fake := reloadingController(t, configFile, localrpc.Response{OK: true, Results: []localrpc.Result{
		{Name: "api", Action: string(process.ReloadChanged), Started: true},
		{Name: "cache", Action: string(process.ReloadUnchanged)},
		{Name: "db", Action: string(process.ReloadUnchanged)},
		{Name: "legacy", Action: string(process.ReloadRemoved)},
		{Name: "paused", Action: string(process.ReloadChanged)},
		{Name: "worker", Action: string(process.ReloadAdded), Started: true},
	}})

	var code int
	stdout, stderr := captureOutput(t, func() { code = RunReloadOperation("processes.yml", false, dir) })
	if code != ExitOK {
		t.Fatalf("reload: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	for _, expected := range []string{
		"配置已重载: " + configFile,
		"[新增] worker",
		"已启动",
		"[变更] api",
		"已按新配置重新启动",
		"[变更] paused",
		"保持停止",
		"[删除] legacy",
		"其余 2 个进程配置未变",
	} {
		if !strings.Contains(stdout, expected) {
			t.Errorf("output is missing %q:\n%s", expected, stdout)
		}
	}
	if strings.Contains(stdout, "cache") || strings.Contains(stdout, "失败") {
		t.Errorf("untouched processes or failures should not be listed:\n%s", stdout)
	}
	if reloadRequests(fake) != 1 {
		t.Fatalf("controller received %d reload requests, want 1", reloadRequests(fake))
	}
}

func TestReloadOperationNothingChanged(t *testing.T) {
	dir, _ := reloadingController(t, "processes.yml", localrpc.Response{OK: true, Results: []localrpc.Result{
		{Name: "api", Action: string(process.ReloadUnchanged)},
		{Name: "db", Action: string(process.ReloadUnchanged)},
	}})
	var code int
	stdout, _ := captureOutput(t, func() { code = RunReloadOperation("processes.yml", false, dir) })
	if code != ExitOK || !strings.Contains(stdout, "配置没有变化") {
		t.Fatalf("no-op reload: code=%d stdout=%q", code, stdout)
	}
}

// 配置已生效但有进程处理失败：必须以非零退出码结束，并指出是哪个进程、为什么。
func TestReloadOperationFailsWhenAProcessFails(t *testing.T) {
	dir, _ := reloadingController(t, "processes.yml", localrpc.Response{OK: false, Results: []localrpc.Result{
		{Name: "api", Action: string(process.ReloadChanged), Error: "等待就绪: 进程退出，退出码 1"},
		{Name: "db", Action: string(process.ReloadUnchanged)},
	}})
	var code int
	stdout, _ := captureOutput(t, func() { code = RunReloadOperation("processes.yml", false, dir) })
	if code != ExitError {
		t.Fatalf("reload with a failed process must not exit 0: stdout=%q", stdout)
	}
	if !strings.Contains(stdout, "[变更] api") || !strings.Contains(stdout, "失败: 等待就绪") || !strings.Contains(stdout, "有 1 个进程处理失败") {
		t.Fatalf("failure is not reported:\n%s", stdout)
	}
}

// 配置未能加载或校验不通过：没有任何进程受影响，输出里要说清楚这一点。
func TestReloadOperationRejectedConfig(t *testing.T) {
	dir, _ := reloadingController(t, "processes.yml", localrpc.ErrorResponse(fmt.Errorf("进程 api 依赖的进程不存在: ghost")))
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunReloadOperation("processes.yml", false, dir) })
	if code != ExitError || !strings.Contains(stderr, "未做任何变更") || !strings.Contains(stderr, "ghost") {
		t.Fatalf("rejected reload: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if strings.Contains(stdout, "配置已重载") {
		t.Fatalf("a rejected reload must not claim success:\n%s", stdout)
	}
}

func TestReloadOperationNeedsRunningController(t *testing.T) {
	var code int
	_, stderr := captureOutput(t, func() { code = RunReloadOperation("processes.yml", false, t.TempDir()) })
	if code != ExitError || !strings.Contains(stderr, "未运行") {
		t.Fatalf("reload without controller: code=%d stderr=%q", code, stderr)
	}
}

// reload 重新读取的是控制器正在使用的文件；命令行指定了另一份配置时不能悄悄忽略它。
func TestReloadOperationRejectsDifferentConfigFile(t *testing.T) {
	running := filepath.Join(t.TempDir(), "processes.yml")
	dir, fake := reloadingController(t, running, localrpc.Response{OK: true})

	var code int
	_, stderr := captureOutput(t, func() { code = RunReloadOperation(filepath.Join(t.TempDir(), "other.yml"), true, dir) })
	if code != ExitError || !strings.Contains(stderr, "restart") || !strings.Contains(stderr, running) {
		t.Fatalf("reload with another config: code=%d stderr=%q", code, stderr)
	}
	if reloadRequests(fake) != 0 {
		t.Fatal("reload was sent although the command line named a different configuration file")
	}

	// 显式指定的就是控制器正在使用的那一份：照常重载。
	stdout, stderr := captureOutput(t, func() { code = RunReloadOperation(running, true, dir) })
	if code != ExitOK || reloadRequests(fake) != 1 {
		t.Fatalf("reload naming the running config: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestReloadClientWaitsLongerThanControllerBudget(t *testing.T) {
	if wait := app.RPCReloadTimeout + rpcClientGrace; wait <= app.RPCReloadTimeout || wait >= localrpc.MaxRequestDuration {
		t.Fatalf("reload client wait %s must exceed the controller budget %s and stay below the transport limit %s",
			wait, app.RPCReloadTimeout, localrpc.MaxRequestDuration)
	}
}
