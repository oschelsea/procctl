package process

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

func TestNetworkHealthProberTCPAndHTTP(t *testing.T) {
	prober := NewNetworkHealthProber()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Disabled 直接通过
	if err := prober.Probe(ctx, config.HealthSpec{Type: config.HealthDisabled}); err != nil {
		t.Fatalf("disabled probe failed: %v", err)
	}

	// HTTP 200 与非 2xx
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthTCP,
		Address: addr,
		Timeout: time.Second,
	}); err != nil {
		t.Fatalf("tcp probe failed: %v", err)
	}
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: addr,
		Path:    "ok",
		Timeout: time.Second,
	}); err != nil {
		t.Fatalf("http /ok probe failed: %v", err)
	}
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: addr,
		Path:    "/fail",
		Timeout: time.Second,
	}); err == nil {
		t.Fatal("expected http 503 probe failure")
	}
}

// readProbeRequest 读完探测请求的全部请求头。
func readProbeRequest(conn net.Conn) {
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		if err != nil || line == "\r\n" {
			return
		}
	}
}

// serveProbeOnce 启动一个只处理一次连接的服务端：读完请求后交给 respond，返回监听地址。
func serveProbeOnce(t *testing.T, respond func(conn net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		readProbeRequest(conn)
		respond(conn)
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return ln.Addr().String()
}

// 状态行还没发完服务就卡住：探测必须按超时失败，不能拿已经收到的半截 "HTTP/1.0 200" 判为健康。
func TestNetworkHealthProberFailsWhenStatusLineIsCutShort(t *testing.T) {
	release := make(chan struct{})
	addr := serveProbeOnce(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("HTTP/1.0 200"))
		<-release
	})
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := NewNetworkHealthProber().Probe(ctx, config.HealthSpec{
		Type: config.HealthHTTP, Address: addr, Path: "/health", Timeout: 300 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("a response that stalls in the middle of the status line was reported healthy")
	}
	if !strings.Contains(err.Error(), "读取 HTTP 健康检查响应失败") {
		t.Fatalf("error should report the underlying I/O failure, got: %v", err)
	}
}

// 对端正常关闭而状态行末尾没有换行：仍按完整状态行处理。
func TestNetworkHealthProberAcceptsStatusLineWithoutNewlineOnEOF(t *testing.T) {
	addr := serveProbeOnce(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("HTTP/1.0 204 No Content"))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := NewNetworkHealthProber().Probe(ctx, config.HealthSpec{
		Type: config.HealthHTTP, Address: addr, Path: "/health", Timeout: 2 * time.Second,
	}); err != nil {
		t.Fatalf("complete status line without trailing newline was rejected: %v", err)
	}
}

// 无法解析的状态行会被回显到错误信息里，而错误信息会进入 lastError、状态快照和日志，必须限制长度。
func TestNetworkHealthProberAbbreviatesEchoedStatusLine(t *testing.T) {
	addr := serveProbeOnce(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte(strings.Repeat("B", 4000) + "\r\n"))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := NewNetworkHealthProber().Probe(ctx, config.HealthSpec{
		Type: config.HealthHTTP, Address: addr, Path: "/health", Timeout: 2 * time.Second,
	})
	if err == nil || !strings.Contains(err.Error(), "无效 HTTP 状态行") {
		t.Fatalf("expected an invalid status line error, got: %v", err)
	}
	if len(err.Error()) > 400 {
		t.Fatalf("error message echoes %d bytes of the peer's response", len(err.Error()))
	}
}

func TestNetworkHealthProberRejectsEmptyHostAndOversizedLine(t *testing.T) {
	prober := NewNetworkHealthProber()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 省略主机名时能连上本机端口，但请求缺少有效的 Host：必须因此失败，而不是因为没有服务在监听。
	_, port, err := net.SplitHostPort(serveProbeOnce(t, func(conn net.Conn) { _, _ = conn.Write([]byte("HTTP/1.0 200 OK\r\n\r\n")) }))
	if err != nil {
		t.Fatal(err)
	}
	if err := prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: ":" + port,
		Path:    "/health",
		Timeout: 3 * time.Second,
	}); err == nil || !strings.Contains(err.Error(), "缺少有效主机名") {
		t.Fatalf("empty HTTP host = %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		// 先读完请求再响应：带着未读数据关闭连接时系统发送的是 RST 而不是 FIN，
		// 客户端可能在读满之前就收到连接重置，测试结果会随时序变化。
		readProbeRequest(conn)
		chunk := []byte(strings.Repeat("A", maxHealthResponseLineBytes+1024))
		_, _ = conn.Write(chunk)
	}()

	err = prober.Probe(ctx, config.HealthSpec{
		Type:    config.HealthHTTP,
		Address: ln.Addr().String(),
		Path:    "/health",
		Timeout: time.Second,
	})
	<-done
	if err == nil {
		t.Fatal("expected error for oversized HTTP status line")
	}
	if !strings.Contains(fmt.Sprint(err), "过长") {
		t.Fatalf("unexpected error for oversized line: %v", err)
	}
}
