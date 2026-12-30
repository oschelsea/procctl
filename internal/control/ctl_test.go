package control

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"procctl/internal/app"
	"procctl/internal/localrpc"
	"procctl/process"
)

// captureOutput 捕获 fn 执行期间写到标准输出与标准错误的内容。
func captureOutput(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	outReader, outWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errReader, errWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousOut, previousErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outWriter, errWriter
	read := func(reader *os.File) chan string {
		result := make(chan string, 1)
		go func() {
			data, _ := io.ReadAll(reader)
			result <- string(data)
		}()
		return result
	}
	outCh, errCh := read(outReader), read(errReader)
	fn()
	os.Stdout, os.Stderr = previousOut, previousErr
	_ = outWriter.Close()
	_ = errWriter.Close()
	stdout, stderr = <-outCh, <-errCh
	_ = outReader.Close()
	_ = errReader.Close()
	return stdout, stderr
}

// fakeController 启动一个本机 RPC 服务充当控制器，记录收到的请求。
type fakeController struct {
	mu       sync.Mutex
	requests []localrpc.Request
}

func (f *fakeController) received() []localrpc.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]localrpc.Request(nil), f.requests...)
}

func startFakeController(t *testing.T, respond func(localrpc.Request) localrpc.Response) (string, *fakeController) {
	t.Helper()
	dir := t.TempDir()
	fake := &fakeController{}
	server, err := localrpc.StartServer(dir, func(_ context.Context, request localrpc.Request) localrpc.Response {
		fake.mu.Lock()
		fake.requests = append(fake.requests, request)
		fake.mu.Unlock()
		return respond(request)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Close(ctx)
	})
	return dir, fake
}

// 后台模式下必须能对单个受管进程执行启停：请求原样送达控制器，结果体现在输出与退出码上。
func TestProcessOperationForwardsToController(t *testing.T) {
	dir, fake := startFakeController(t, func(request localrpc.Request) localrpc.Response {
		if request.Name == "broken" {
			return localrpc.ErrorResponse(fmt.Errorf("进程不存在: broken"))
		}
		return localrpc.Response{OK: true}
	})

	for action, label := range map[string]string{"start": "启动", "stop": "停止", "restart": "重启"} {
		var code int
		stdout, stderr := captureOutput(t, func() { code = RunProcessOperation(dir, action, "api") })
		if code != ExitOK || !strings.Contains(stdout, label+" api 成功") {
			t.Fatalf("ctl %s api: code=%d stdout=%q stderr=%q", action, code, stdout, stderr)
		}
		requests := fake.received()
		last := requests[len(requests)-1]
		if last.Method != action || last.Name != "api" {
			t.Fatalf("ctl %s api sent %+v to the controller", action, last)
		}
	}

	var code int
	_, stderr := captureOutput(t, func() { code = RunProcessOperation(dir, "restart", "broken") })
	if code != ExitError || !strings.Contains(stderr, "重启 broken 失败") || !strings.Contains(stderr, "进程不存在") {
		t.Fatalf("failed operation: code=%d stderr=%q", code, stderr)
	}
}

func TestProcessOperationStatus(t *testing.T) {
	dir, _ := startFakeController(t, func(localrpc.Request) localrpc.Response {
		return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{
			State: "RUNNING",
			Processes: []process.ProcessSnapshot{
				{Name: "api", Enabled: true, Phase: process.PhaseRunning, Health: process.HealthHealthy, PID: 4321},
				{Name: "worker", Enabled: true, Phase: process.PhaseBackoff, LastError: "进程退出，退出码 1"},
			},
		}}
	})

	var code int
	stdout, _ := captureOutput(t, func() { code = RunProcessOperation(dir, "status", "") })
	if code != ExitOK || !strings.Contains(stdout, "api") || !strings.Contains(stdout, "worker") {
		t.Fatalf("ctl status: code=%d stdout=%q", code, stdout)
	}

	stdout, _ = captureOutput(t, func() { code = RunProcessOperation(dir, "status", "worker") })
	if code != ExitOK || !strings.Contains(stdout, "BACKOFF") || strings.Contains(stdout, "api") {
		t.Fatalf("ctl status worker should print only that process: code=%d stdout=%q", code, stdout)
	}

	_, stderr := captureOutput(t, func() { code = RunProcessOperation(dir, "status", "missing") })
	if code != ExitError || !strings.Contains(stderr, "进程不存在") {
		t.Fatalf("ctl status missing: code=%d stderr=%q", code, stderr)
	}
}

func TestProcessOperationStopAllReportsEachResult(t *testing.T) {
	dir, fake := startFakeController(t, func(localrpc.Request) localrpc.Response {
		return localrpc.Response{OK: false, Results: []localrpc.Result{
			{Name: "api"},
			{Name: "db", Error: "停止超时"},
		}}
	})
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunProcessOperation(dir, "stop-all", "") })
	if code != ExitError {
		t.Fatalf("stop-all with a failed process returned %d, want %d", code, ExitError)
	}
	if !strings.Contains(stdout, "停止 api 成功") || !strings.Contains(stderr, "停止 db 失败: 停止超时") {
		t.Fatalf("stop-all output: stdout=%q stderr=%q", stdout, stderr)
	}
	if requests := fake.received(); len(requests) != 2 || requests[0].Method != "ping" || requests[1].Method != "stop-all" {
		t.Fatalf("stop-all sent %+v", requests)
	}
}

// 控制器只回报停止失败的进程：全部成功时结果列表为空，仍须给出明确的成功提示。
func TestProcessOperationStopAllSuccessIsNotSilent(t *testing.T) {
	dir, _ := startFakeController(t, func(localrpc.Request) localrpc.Response {
		return localrpc.Response{OK: true}
	})
	var code int
	stdout, stderr := captureOutput(t, func() { code = RunProcessOperation(dir, "stop-all", "") })
	if code != ExitOK || !strings.Contains(stdout, "已停止全部受管进程") {
		t.Fatalf("stop-all success: code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

// 用法错误在本地发现，不应发出任何请求。
func TestProcessOperationRejectsBadUsageWithoutCallingController(t *testing.T) {
	dir, fake := startFakeController(t, func(localrpc.Request) localrpc.Response {
		return localrpc.Response{OK: true}
	})
	for _, c := range [][2]string{{"start", ""}, {"bogus", "api"}, {"stop-all", "api"}} {
		var code int
		_, stderr := captureOutput(t, func() { code = RunProcessOperation(dir, c[0], c[1]) })
		if code != ExitUsage || stderr == "" {
			t.Fatalf("ctl %s %q: code=%d stderr=%q, want usage error", c[0], c[1], code, stderr)
		}
	}
	if requests := fake.received(); len(requests) != 0 {
		t.Fatalf("usage errors reached the controller: %+v", requests)
	}
}

func TestProcessOperationWhenControllerNotRunning(t *testing.T) {
	var code int
	start := time.Now()
	_, stderr := captureOutput(t, func() { code = RunProcessOperation(t.TempDir(), "restart", "api") })
	if code != ExitError || !strings.Contains(stderr, "未运行") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("took %s to notice that no controller is running", elapsed)
	}
}

// 客户端等待时限必须大于控制器处理请求的预算，否则控制器仍在正常处理时客户端就先报超时。
func TestProcessActionTimeoutsExceedControllerBudgets(t *testing.T) {
	for _, action := range []string{"start", "stop", "restart"} {
		if processActions[action].timeout <= app.RPCProcessOpTimeout {
			t.Fatalf("ctl %s waits %s, controller budget is %s", action, processActions[action].timeout, app.RPCProcessOpTimeout)
		}
	}
	if processActions["stop-all"].timeout <= app.RPCStopAllTimeout {
		t.Fatalf("ctl stop-all waits %s, controller budget is %s", processActions["stop-all"].timeout, app.RPCStopAllTimeout)
	}
}
