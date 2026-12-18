package localrpc

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConcurrentRequestResponse(t *testing.T) {
	dir := t.TempDir()
	server, err := StartServer(dir, func(ctx context.Context, request Request) Response {
		return Response{OK: true, Results: []Result{{Name: request.Name}}}
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer server.Close(ctx)

	const count = 20
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			name := fmt.Sprintf("request-%d", index)
			response, err := Call(ctx, dir, Request{Method: "echo", Name: name})
			if err != nil {
				errs <- err
				return
			}
			if !response.OK || len(response.Results) != 1 || response.Results[0].Name != name {
				errs <- fmt.Errorf("response mismatch for %s: %+v", name, response)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestServerRejectsDuplicateEndpointAndClosesIdle(t *testing.T) {
	dir := t.TempDir()
	handler := func(ctx context.Context, request Request) Response {
		return Response{OK: true}
	}
	server, err := StartServer(dir, handler)
	if err != nil {
		t.Fatal(err)
	}

	if second, dupErr := StartServer(dir, handler); dupErr == nil {
		_ = second.Close(context.Background())
		t.Fatal("expected error when starting duplicate server on same dataDir")
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := server.Close(closeCtx); err != nil {
		t.Fatalf("idle server Close failed: %v", err)
	}
}

func TestServerRejectsOversizedRequestAndClientTimeout(t *testing.T) {
	dir := t.TempDir()
	server, err := StartServer(dir, func(ctx context.Context, request Request) Response {
		if request.Method == "slow" {
			select {
			case <-ctx.Done():
				return ErrorResponse(ctx.Err())
			case <-time.After(2 * time.Second):
			}
		}
		return Response{OK: true}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Close(ctx)
	}()

	// 超大请求体应被 LimitReader 拒绝
	conn, err := dial(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	huge := `{"version":1,"method":"ping","name":"` + strings.Repeat("x", maxRPCRequestBytes+1024) + `"}`
	_, _ = conn.Write([]byte(huge))
	buf := make([]byte, 4096)
	n, _ := conn.Read(buf)
	_ = conn.Close()
	if !strings.Contains(string(buf[:n]), `"ok":false`) {
		t.Fatalf("expected oversized request rejection, got %q", string(buf[:n]))
	}

	// 客户端超时应触发 ErrDeadlineExceeded，且不阻塞或破坏服务端
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel()
	if _, err := Call(shortCtx, dir, Request{Method: "slow"}); err == nil {
		t.Fatal("expected timeout error from slow RPC")
	}

	okCtx, okCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer okCancel()
	resp, err := Call(okCtx, dir, Request{Method: "ping"})
	if err != nil || !resp.OK {
		t.Fatalf("server unhealthy after client timeout: resp=%+v err=%v", resp, err)
	}
}
