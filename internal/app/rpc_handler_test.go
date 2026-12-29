package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"procctl/internal/localrpc"
	"procctl/process"
)

// 关闭开始后：拉起进程的请求一律拒绝，查询仍可用；停止由关闭流程接手，如实告知而不谎称已停止。
func TestRPCDuringShutdown(t *testing.T) {
	rt, _ := newRunningTestRuntime(t, "web")
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		// 重复的关闭请求不得阻塞（通道容量有限）。
		if response := rt.handleRPC(ctx, localrpc.Request{Method: "shutdown"}); !response.OK {
			t.Fatalf("shutdown = %+v", response)
		}
	}
	for _, method := range []string{"start", "restart", "reload", "stop"} {
		if response := rt.handleRPC(ctx, localrpc.Request{Method: method, Name: "web"}); response.OK || !strings.Contains(response.Error, "正在关闭") {
			t.Errorf("%s = %+v", method, response)
		}
	}
	if response := rt.handleRPC(ctx, localrpc.Request{Method: "stop-all"}); response.OK || !strings.Contains(response.Results[0].Error, "由关闭流程继续停止") {
		t.Errorf("stop-all = %+v", response)
	}
	for _, method := range []string{"ping", "status"} {
		if response := rt.handleRPC(ctx, localrpc.Request{Method: method, Name: "web"}); !response.OK {
			t.Errorf("%s = %+v", method, response)
		}
	}
	if reason := <-rt.ShutdownRequests(); reason != "RPC" {
		t.Errorf("reason = %q", reason)
	}
}

func TestRPCRejectsUnknownMethodsAndProcesses(t *testing.T) {
	rt, _ := newRunningTestRuntime(t, "web")
	for _, request := range []localrpc.Request{
		{Method: ""}, {Method: "STATUS"}, {Method: "exec"}, {Method: "start"}, {Method: "stop", Name: "ghost"}, {Method: "restart", Name: "WEB"},
	} {
		if response := rt.handleRPC(context.Background(), request); response.OK || response.Error == "" {
			t.Errorf("%+v = %+v", request, response)
		}
	}
}

// 任何一个进程失败，整体就不是 OK，且每个进程的结果都要带回去。
func TestRPCResultMapping(t *testing.T) {
	failure := errors.New("拒绝访问")
	response := rpcResults([]process.ProcessOperationResult{{Name: "a"}, {Name: "b", Err: failure}})
	if response.OK || len(response.Results) != 2 || response.Results[0].Error != "" || response.Results[1] != (localrpc.Result{Name: "b", Error: "拒绝访问"}) {
		t.Errorf("rpcResults = %+v", response)
	}
	reload := rpcReloadResults([]process.ReloadResult{
		{Name: "a", Action: process.ReloadAdded, Started: true}, {Name: "b", Action: process.ReloadChanged, Err: failure},
	})
	if reload.OK || reload.Results[0] != (localrpc.Result{Name: "a", Action: "added", Started: true}) || reload.Results[1].Error != "拒绝访问" {
		t.Errorf("rpcReloadResults = %+v", reload)
	}
	for name, empty := range map[string]localrpc.Response{"results": rpcResults(nil), "reload": rpcReloadResults(nil), "error": rpcError(nil)} {
		if !empty.OK || empty.Error != "" || len(empty.Results) != 0 {
			t.Errorf("%s of nothing = %+v", name, empty)
		}
	}
}

func TestStartRPCIsIdempotentAndStopIsSafe(t *testing.T) {
	rt, _ := newRunningTestRuntime(t, "web")
	dir := t.TempDir()
	if err := rt.stopRPC(context.Background()); err != nil {
		t.Fatalf("stop before start: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := rt.StartRPC(dir); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := callRPC(t, dir, localrpc.Request{Method: "ping"}); err != nil {
		t.Fatal(err)
	}
	rt.DoShutdown()
	rt.DoShutdown()
	if _, err := callRPC(t, dir, localrpc.Request{Method: "ping"}); err == nil {
		t.Fatal("RPC is still served after shutdown")
	}
}

// 处理某个 RPC 请求时发生 panic，不得让控制器崩溃（受管进程会成为孤儿）：
// 调用方收到错误，日志留下方法名与堆栈，RPC 服务继续受理后续请求，受管进程不受影响。
func TestRPCHandlerPanicDoesNotCrashController(t *testing.T) {
	rt, pid := newRunningTestRuntime(t, "web")
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	defer slog.SetDefault(previous)
	dir := t.TempDir()
	if err := rt.StartRPC(dir); err != nil {
		t.Fatal(err)
	}

	// 去掉状态写入器，status 请求会解引用空指针。
	writer := rt.sw
	rt.sw = nil
	response, err := callRPC(t, dir, localrpc.Request{Method: "status", Name: "web"})
	rt.sw = writer
	if err != nil {
		t.Fatalf("调用方应收到一条错误响应，而不是断开的连接: %v", err)
	}
	if response.OK || !strings.Contains(response.Error, "控制器内部错误") || response.Status != nil {
		t.Fatalf("response = %+v", response)
	}
	for _, want := range []string{"处理本机 RPC 请求时发生 panic", "method=status", "name=web", "handleRPC"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("日志缺少 %q:\n%s", want, logged.String())
		}
	}

	if response, err := callRPC(t, dir, localrpc.Request{Method: "ping"}); err != nil || !response.OK {
		t.Fatalf("panic 之后 RPC 不再可用: %+v, %v", response, err)
	}
	response, err = callRPC(t, dir, localrpc.Request{Method: "status"})
	if err != nil || !response.OK || len(response.Status.Processes) != 1 {
		t.Fatalf("status = %+v, %v", response, err)
	}
	if got := response.Status.Processes[0]; got.Phase != process.PhaseRunning || got.PID != pid {
		t.Errorf("受管进程受到影响: %+v", got)
	}
	// 直接调用处理函数同样只得到错误响应（命名返回值由 recover 改写）。
	rt.sw = nil
	direct := rt.handleRPC(context.Background(), localrpc.Request{Method: "status"})
	rt.sw = writer
	if direct.OK || direct.Error == "" {
		t.Errorf("direct = %+v", direct)
	}
}
