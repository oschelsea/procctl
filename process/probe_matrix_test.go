package process

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

func httpSpec(address string) config.HealthSpec {
	return config.HealthSpec{Type: config.HealthHTTP, Address: address, Path: "/", Timeout: 5 * time.Second}
}

// 只有 2xx 算健康：重定向与鉴权失败都不算。
func TestHTTPProbeStatusCodes(t *testing.T) {
	for _, tc := range []struct {
		status  string
		healthy bool
	}{
		{"200 OK", true}, {"204 No Content", true}, {"299", true},
		{"199 X", false}, {"301 Moved", false}, {"401 Unauthorized", false}, {"404 Not Found", false}, {"500 Oops", false}, {"503 Busy", false},
		{"-200 X", false}, {"abc OK", false}, {"", false},
	} {
		address := serveProbeOnce(t, func(conn net.Conn) { fmt.Fprintf(conn, "HTTP/1.1 %s\r\n\r\n", tc.status) })
		err := NewNetworkHealthProber().Probe(testCtx(t, waitLimit), httpSpec(address))
		if (err == nil) != tc.healthy {
			t.Errorf("status %q: err = %v, want healthy = %v", tc.status, err, tc.healthy)
		}
	}
}

// 端口被另一种协议的服务占用时，它的应答第二段碰巧是 2xx 也不能算健康。
func TestHTTPProbeRequiresHTTPStatusLine(t *testing.T) {
	for _, response := range []string{"QUEUE 250 ready\r\n", "220 220 mail ESMTP\r\n", "http 200 OK\r\n", "HTTP/1.1\r\n", "\r\n"} {
		address := serveProbeOnce(t, func(conn net.Conn) { fmt.Fprint(conn, response) })
		err := NewNetworkHealthProber().Probe(testCtx(t, waitLimit), httpSpec(address))
		if err == nil || !strings.Contains(err.Error(), "无效 HTTP 状态行") {
			t.Errorf("response %q: err = %v", response, err)
		}
	}
}

// 请求行、Host 头与路径必须合法：路径缺少前导斜杠时自动补全，查询串保留。
func TestHTTPProbeRequest(t *testing.T) {
	for path, want := range map[string]string{"": "/", "/": "/", "health": "/health", "/live?full=1": "/live?full=1"} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		received := make(chan string, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			buffer := make([]byte, 4096)
			total := 0
			for !strings.Contains(string(buffer[:total]), "\r\n\r\n") {
				n, err := conn.Read(buffer[total:])
				if err != nil {
					break
				}
				total += n
			}
			received <- string(buffer[:total])
			fmt.Fprint(conn, "HTTP/1.0 200 OK\r\n\r\n")
		}()
		spec := httpSpec(listener.Addr().String())
		spec.Path = path
		if err := NewNetworkHealthProber().Probe(testCtx(t, waitLimit), spec); err != nil {
			t.Errorf("path %q: %v", path, err)
		}
		listener.Close()
		request := <-received
		if !strings.HasPrefix(request, "GET "+want+" HTTP/1.0\r\n") || !strings.Contains(request, "\r\nHost: "+spec.Address+"\r\n") {
			t.Errorf("path %q: request = %q", path, request)
		}
	}
}

func TestProbeEdgeCases(t *testing.T) {
	prober := NewNetworkHealthProber()
	if err := prober.Probe(testCtx(t, waitLimit), config.HealthSpec{Type: config.HealthDisabled, Address: "not an address"}); err != nil {
		t.Errorf("disabled probe = %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	injected := httpSpec(address)
	injected.Path = "/ok HTTP/1.0\r\nX-Injected: 1"
	if err := prober.Probe(testCtx(t, waitLimit), injected); err == nil || !strings.Contains(err.Error(), "换行") {
		t.Errorf("path with a line break = %v", err)
	}
	// 接受连接但不响应：TCP 健康，HTTP 必须按 timeout 失败，且 ctx 更早到期时以 ctx 为准。
	if err := prober.Probe(testCtx(t, waitLimit), config.HealthSpec{Type: config.HealthTCP, Address: address, Timeout: time.Second}); err != nil {
		t.Errorf("tcp probe = %v", err)
	}
	for name, limits := range map[string][2]time.Duration{"timeout": {150 * time.Millisecond, 10 * time.Second}, "ctx": {10 * time.Second, 150 * time.Millisecond}} {
		silent := httpSpec(address)
		silent.Timeout = limits[0]
		begin := time.Now()
		if err := prober.Probe(testCtx(t, limits[1]), silent); err == nil {
			t.Errorf("%s: silent server is healthy", name)
		}
		if elapsed := time.Since(begin); elapsed > 3*time.Second {
			t.Errorf("%s: probe took %s", name, elapsed)
		}
	}
	listener.Close()
	if err := prober.Probe(testCtx(t, waitLimit), config.HealthSpec{Type: config.HealthTCP, Address: address, Timeout: 3 * time.Second}); err == nil {
		t.Error("closed port is healthy")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := prober.Probe(canceled, httpSpec(address)); err == nil {
		t.Error("canceled probe succeeded")
	}
}

func TestAbbreviateCountsCharacters(t *testing.T) {
	for _, tc := range [][2]string{{"", ""}, {"四个汉字", "四个汉字"}, {"五个汉字啊", "五个汉字..."}, {"abcd", "abcd"}} {
		if got := abbreviate(tc[0], 4); got != tc[1] {
			t.Errorf("abbreviate(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}
