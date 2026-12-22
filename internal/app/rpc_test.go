package app

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"procctl/config"
	"procctl/internal/localrpc"
	"procctl/process"
)

func TestRPCHelperProcess(t *testing.T) {
	if os.Getenv("GO_APP_RPC_HELPER") != "1" {
		return
	}
	time.Sleep(300 * time.Second)
}

func TestControllerRuntimeRPCConcurrentLifecycle(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := config.ProcessSpec{
		Name:      "rpc-process",
		Enabled:   true,
		AutoStart: false,
		Exec: config.ExecSpec{
			Command:    executable,
			Args:       []string{"-test.run=TestRPCHelperProcess"},
			WorkingDir: t.TempDir(),
			Environment: map[string]string{
				"GO_APP_RPC_HELPER": "1",
			},
		},
		Restart: config.RestartSpec{
			Policy:       config.RestartNever,
			MaxAttempts:  0,
			InitialDelay: time.Second,
			MaxDelay:     time.Minute,
			Multiplier:   2,
		},
		Health:   config.HealthSpec{Type: config.HealthDisabled},
		Shutdown: config.ShutdownSpec{Timeout: 100 * time.Millisecond},
	}
	controller, err := process.NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	statusWriter := NewStatusWriter(controller, dataDir+string(os.PathSeparator)+StatusFileName, "test.yml")
	statusWriter.Start()
	runtime := &ControllerRuntime{
		controller: controller,
		sw:         statusWriter,
		shutdownCh: make(chan string, 2),
	}
	if err := runtime.StartRPC(dataDir); err != nil {
		t.Fatal(err)
	}

	call := func(method string) localrpc.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		response, err := localrpc.Call(ctx, dataDir, localrpc.Request{Method: method, Name: spec.Name})
		if err != nil {
			t.Fatalf("%s RPC: %v", method, err)
		}
		return response
	}
	if response := call("start"); !response.OK {
		t.Fatalf("start response: %+v", response)
	}

	responses := make(chan localrpc.Response, 16)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			response, callErr := localrpc.Call(ctx, dataDir, localrpc.Request{Method: "status"})
			if callErr != nil {
				responses <- localrpc.ErrorResponse(callErr)
				return
			}
			responses <- response
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		response, callErr := localrpc.Call(ctx, dataDir, localrpc.Request{Method: "stop", Name: spec.Name})
		if callErr != nil {
			responses <- localrpc.ErrorResponse(callErr)
			return
		}
		responses <- response
	}()
	wg.Wait()
	close(responses)
	for response := range responses {
		if !response.OK {
			t.Fatalf("concurrent RPC response: %+v", response)
		}
		if response.Status != nil && (response.Status.ControllerPID != os.Getpid() || len(response.Status.Processes) != 1) {
			t.Fatalf("status response correlation failed: %+v", response.Status)
		}
	}

	if response := call("shutdown"); !response.OK {
		t.Fatalf("shutdown response: %+v", response)
	}
	select {
	case reason := <-runtime.ShutdownRequests():
		if reason != "RPC" {
			t.Fatalf("shutdown reason = %q", reason)
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown request was not delivered")
	}
	if response := call("start"); response.OK {
		t.Fatalf("start was accepted after shutdown gate closed: %+v", response)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := runtime.stopRPC(closeCtx); err != nil {
		t.Fatal(err)
	}
	probeCtx, probeCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer probeCancel()
	if _, err := localrpc.Call(probeCtx, dataDir, localrpc.Request{Method: "status"}); err == nil {
		t.Fatal("RPC endpoint remained reachable after server close")
	}
	for _, result := range controller.Shutdown(closeCtx) {
		if result.Err != nil {
			t.Fatalf("controller shutdown: %v", result.Err)
		}
	}
	statusWriter.WriteFinal()
}

func TestRPCStopAllInheritsRequestCancellation(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spec := config.ProcessSpec{
		Name:      "cancel-stop-all",
		Enabled:   true,
		AutoStart: false,
		Exec: config.ExecSpec{
			Command:    executable,
			Args:       []string{"-test.run=TestRPCHelperProcess"},
			WorkingDir: t.TempDir(),
			Environment: map[string]string{
				"GO_APP_RPC_HELPER": "1",
			},
		},
		Restart: config.RestartSpec{
			Policy:       config.RestartNever,
			MaxAttempts:  0,
			InitialDelay: time.Second,
			MaxDelay:     time.Minute,
			Multiplier:   2,
		},
		Health: config.HealthSpec{Type: config.HealthDisabled},
		Shutdown: config.ShutdownSpec{
			Command: executable,
			Args:    []string{"-test.run=TestRPCHelperProcess"},
			Timeout: 30 * time.Second,
		},
	}
	controller, err := process.NewController([]config.ProcessSpec{spec}, nil)
	if err != nil {
		t.Fatal(err)
	}
	startCtx, startCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startCancel()
	if err := controller.StartProcess(startCtx, spec.Name); err != nil {
		t.Fatal(err)
	}
	runtime := &ControllerRuntime{controller: controller, shutdownCh: make(chan string, 1)}

	requestCtx, cancelRequest := context.WithCancel(context.Background())
	responseCh := make(chan localrpc.Response, 1)
	go func() {
		responseCh <- runtime.handleRPC(requestCtx, localrpc.Request{Method: "stop-all"})
	}()
	time.Sleep(100 * time.Millisecond)
	cancelRequest()
	select {
	case response := <-responseCh:
		if response.OK {
			t.Fatalf("canceled stop-all unexpectedly succeeded: %+v", response)
		}
	case <-time.After(time.Second):
		t.Fatal("stop-all did not respond to request cancellation")
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer shutdownCancel()
	for _, result := range controller.Shutdown(shutdownCtx) {
		if result.Err != nil {
			t.Logf("shutdown fallback: %s: %v", result.Name, result.Err)
		}
	}
}

// 各方法的处理预算必须落在传输层硬上限之内，否则会在传输层被提前截断
// （stop-all 曾声明 5 分钟预算，实际被 2 分钟的请求超时截断）。
func TestRPCMethodBudgetsFitTransportLimit(t *testing.T) {
	for name, budget := range map[string]time.Duration{
		"进程操作":     RPCProcessOpTimeout,
		"stop-all": RPCStopAllTimeout,
		"reload":   RPCReloadTimeout,
	} {
		if budget >= localrpc.MaxRequestDuration {
			t.Fatalf("%s 预算 %s 不小于传输层上限 %s", name, budget, localrpc.MaxRequestDuration)
		}
	}
}
