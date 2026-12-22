package localrpc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	maxRPCRequestBytes = 1 << 20 // 限制单个 RPC 请求体最大 1 MiB

	// requestReadTimeout 读取请求体的时限：连接后迟迟不发请求的客户端不应长期占用处理协程。
	requestReadTimeout = 10 * time.Second
	// MaxRequestDuration 单个请求处理时长的硬上限。各方法自己的预算由 handler 设定，
	// 且必须小于该值，否则会在这里被提前截断。
	MaxRequestDuration = 6 * time.Minute
	// responseWriteGrace 处理结束（含因超时结束）后留给回写响应的时间。
	responseWriteGrace = 15 * time.Second
)

type Handler func(context.Context, Request) Response

type Server struct {
	listener    net.Listener
	handler     Handler
	cancel      context.CancelFunc
	done        chan struct{}
	workers     sync.WaitGroup
	cleanup     func()
	cleanupOnce sync.Once
}

func StartServer(dataDir string, handler Handler) (*Server, error) {
	if handler == nil {
		return nil, fmt.Errorf("RPC handler 不能为空")
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return nil, fmt.Errorf("创建 RPC 数据目录失败: %w", err)
	}
	listener, cleanup, err := listen(dataDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	server := &Server{listener: listener, handler: handler, cancel: cancel, done: make(chan struct{}), cleanup: cleanup}
	go server.serve(ctx)
	return server, nil
}

func (s *Server) serve(ctx context.Context) {
	defer close(s.done)
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				time.Sleep(20 * time.Millisecond)
				continue
			}
		}
		select {
		case <-ctx.Done():
			_ = conn.Close()
			return
		default:
		}
		s.workers.Add(1)
		go func() {
			defer s.workers.Done()
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(requestReadTimeout))
			var request Request
			decoder := json.NewDecoder(io.LimitReader(conn, maxRPCRequestBytes))
			if err := decoder.Decode(&request); err != nil {
				_ = json.NewEncoder(conn).Encode(ErrorResponse(fmt.Errorf("解析请求失败: %w", err)))
				return
			}
			if request.Version != ProtocolVersion {
				_ = json.NewEncoder(conn).Encode(ErrorResponse(fmt.Errorf("不支持的 RPC 版本: %d", request.Version)))
				return
			}
			// 连接时限必须晚于处理时限：处理因超时返回后，仍要把各进程的结果写回客户端。
			_ = conn.SetDeadline(time.Now().Add(MaxRequestDuration + responseWriteGrace))
			requestCtx, cancel := context.WithTimeout(ctx, MaxRequestDuration)
			defer cancel()
			response := s.handler(requestCtx, request)
			response.Version = ProtocolVersion
			_ = json.NewEncoder(conn).Encode(response)
		}()
	}
}

func (s *Server) Close(ctx context.Context) error {
	defer s.runCleanup()
	s.cancel()
	_ = s.listener.Close()
	select {
	case <-s.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := make(chan struct{})
	go func() {
		s.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) runCleanup() {
	s.cleanupOnce.Do(func() {
		if s.cleanup != nil {
			s.cleanup()
		}
	})
}

func Call(ctx context.Context, dataDir string, request Request) (Response, error) {
	conn, err := dial(ctx, dataDir)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	request.Version = ProtocolVersion
	if err := json.NewEncoder(conn).Encode(request); err != nil {
		return Response{}, err
	}
	var response Response
	if err := json.NewDecoder(conn).Decode(&response); err != nil {
		return Response{}, err
	}
	if response.Version != ProtocolVersion {
		return Response{}, fmt.Errorf("不支持的 RPC 响应版本: %d", response.Version)
	}
	return response, nil
}
