package app

import (
	"context"
	"fmt"
	"os"
	"time"

	"procctl/internal/localrpc"
	"procctl/process"
)

func (rt *ControllerRuntime) StartRPC(dataDir string) error {
	rt.rpcMu.Lock()
	defer rt.rpcMu.Unlock()
	if rt.rpcServer != nil {
		return nil
	}
	server, err := localrpc.StartServer(dataDir, rt.handleRPC)
	if err != nil {
		return err
	}
	rt.rpcServer = server
	return nil
}

func (rt *ControllerRuntime) stopRPC(ctx context.Context) error {
	rt.rpcMu.Lock()
	server := rt.rpcServer
	rt.rpcServer = nil
	rt.rpcMu.Unlock()
	if server == nil {
		return nil
	}
	return server.Close(ctx)
}

func (rt *ControllerRuntime) ShutdownRequests() <-chan string { return rt.shutdownCh }

func (rt *ControllerRuntime) RequestShutdown(reason string) {
	rt.controller.BeginShutdown()
	select {
	case rt.shutdownCh <- reason:
	default:
	}
}

func (rt *ControllerRuntime) handleRPC(ctx context.Context, request localrpc.Request) localrpc.Response {
	switch request.Method {
	case "ping":
		return localrpc.Response{OK: true}
	case "status":
		status := rt.sw.Snapshot()
		return localrpc.Response{OK: true, Status: &localrpc.StatusPayload{
			SchemaVersion: status.SchemaVersion,
			ControllerPID: os.Getpid(),
			State:         status.State,
			ConfigFile:    status.ConfigFile,
			UpdatedAt:     time.Now(),
			Processes:     rt.controller.Snapshots(),
		}}
	case "start":
		if rt.controller.IsShuttingDown() {
			return rpcError(fmt.Errorf("控制器正在关闭，拒绝启动新进程"))
		}
		return rpcError(rt.controller.StartProcess(ctx, request.Name))
	case "stop":
		return rpcError(rt.controller.StopProcess(ctx, request.Name))
	case "restart":
		if rt.controller.IsShuttingDown() {
			return rpcError(fmt.Errorf("控制器正在关闭，拒绝重启进程"))
		}
		return rpcError(rt.controller.RestartProcess(ctx, request.Name))
	case "stop-all":
		// 保留最长五分钟预算，同时继承 RPC 取消信号，避免关闭期间长期占用 Controller 操作门。
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		return rpcResults(rt.controller.StopAll(stopCtx))
	case "shutdown":
		rt.RequestShutdown("RPC")
		return localrpc.Response{OK: true}
	default:
		return localrpc.ErrorResponse(fmt.Errorf("未知 RPC 方法: %s", request.Method))
	}
}

func rpcError(err error) localrpc.Response {
	if err != nil {
		return localrpc.ErrorResponse(err)
	}
	return localrpc.Response{OK: true}
}

func rpcResults(results []process.ProcessOperationResult) localrpc.Response {
	response := localrpc.Response{OK: true, Results: make([]localrpc.Result, 0, len(results))}
	for _, result := range results {
		entry := localrpc.Result{Name: result.Name}
		if result.Err != nil {
			entry.Error = result.Err.Error()
			response.OK = false
		}
		response.Results = append(response.Results, entry)
	}
	return response
}
