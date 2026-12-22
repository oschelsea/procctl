package app

import (
	"context"
	"fmt"
	"os"
	"time"

	"procctl/internal/localrpc"
	"procctl/process"
)

const (
	// RPCProcessOpTimeout 单个进程 start/stop/restart 请求的处理预算。
	RPCProcessOpTimeout = 2 * time.Minute
	// RPCStopAllTimeout stop-all 请求的处理预算：按依赖层逐层停止，耗时可累加到多个 shutdown.timeout。
	RPCStopAllTimeout = 5 * time.Minute
	// RPCReloadTimeout reload 请求的处理预算：先逐层停止有变化的进程，再逐层启动并等待就绪。
	// 以上预算都必须小于 localrpc.MaxRequestDuration。
	RPCReloadTimeout = 5 * time.Minute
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

// RequestShutdown 登记一次关闭请求（信号、RPC 与服务停止共用），实际关闭由主流程读取后执行。
func (rt *ControllerRuntime) RequestShutdown(reason string) {
	rt.controller.BeginShutdown()
	// 守护模式下主流程同步阻塞在 StartProcesses，只有它返回后才会读取关闭请求。
	// 这里必须同时取消启动编排，否则关闭要等当前依赖层全部就绪或失败才开始。
	if rt.cancelStart != nil {
		rt.cancelStart()
	}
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
		opCtx, cancel := context.WithTimeout(ctx, RPCProcessOpTimeout)
		defer cancel()
		return rpcError(rt.controller.StartProcess(opCtx, request.Name))
	case "stop":
		opCtx, cancel := context.WithTimeout(ctx, RPCProcessOpTimeout)
		defer cancel()
		return rpcError(rt.controller.StopProcess(opCtx, request.Name))
	case "restart":
		if rt.controller.IsShuttingDown() {
			return rpcError(fmt.Errorf("控制器正在关闭，拒绝重启进程"))
		}
		opCtx, cancel := context.WithTimeout(ctx, RPCProcessOpTimeout)
		defer cancel()
		return rpcError(rt.controller.RestartProcess(opCtx, request.Name))
	case "stop-all":
		// 同时继承 RPC 取消信号，避免关闭期间长期占用 Controller 操作门。
		stopCtx, cancel := context.WithTimeout(ctx, RPCStopAllTimeout)
		defer cancel()
		return rpcResults(rt.controller.StopAll(stopCtx))
	case "reload":
		if rt.controller.IsShuttingDown() {
			return rpcError(fmt.Errorf("控制器正在关闭，拒绝重载配置"))
		}
		reloadCtx, cancel := context.WithTimeout(ctx, RPCReloadTimeout)
		defer cancel()
		results, err := rt.Reload(reloadCtx)
		if err != nil {
			return localrpc.ErrorResponse(err)
		}
		return rpcReloadResults(results)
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

// rpcReloadResults 把重载结果转成 RPC 响应：配置已生效，每个进程一条结果；任何一条失败则 OK 为 false。
func rpcReloadResults(results []process.ReloadResult) localrpc.Response {
	response := localrpc.Response{OK: true, Results: make([]localrpc.Result, 0, len(results))}
	for _, result := range results {
		entry := localrpc.Result{Name: result.Name, Action: string(result.Action), Started: result.Started}
		if result.Err != nil {
			entry.Error = result.Err.Error()
			response.OK = false
		}
		response.Results = append(response.Results, entry)
	}
	return response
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
