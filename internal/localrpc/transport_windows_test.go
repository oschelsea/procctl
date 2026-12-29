//go:build windows

package localrpc

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// pipePair 返回一对已连接的命名管道端点。
func pipePair(t *testing.T) (server, client net.Conn) {
	t.Helper()
	dir := t.TempDir()
	listener, cleanup, err := listen(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
		}
		accepted <- conn
	}()
	client, err = dial(testContext(t, 5*time.Second), dir)
	if err != nil {
		t.Fatal(err)
	}
	server = <-accepted
	if server == nil {
		t.FailNow()
	}
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return server, client
}

// 同一目录的不同写法必须得到同一个管道名，不同目录不能相同。
func TestPipePathNormalizesDirectory(t *testing.T) {
	dir := t.TempDir()
	want, err := pipePath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(want, `\\.\pipe\procctl-`) {
		t.Fatalf("pipe path = %q", want)
	}
	t.Chdir(filepath.Dir(dir))
	for _, spelling := range []string{strings.ToUpper(dir), dir + `\`, filepath.Join(dir, "x") + `\..`} {
		if got, _ := pipePath(spelling); got != want {
			t.Errorf("pipePath(%q) = %q, want %q", spelling, got, want)
		}
	}
	if got, _ := pipePath(filepath.Join(dir, "other")); got == want {
		t.Error("different directories share a pipe name")
	}
}

func TestPipeConnTransfersDataAndReportsEOF(t *testing.T) {
	server, client := pipePair(t)
	payload := strings.Repeat("管道", 40000) // 超过 64 KiB 的管道缓冲区
	go func() {
		_, _ = io.WriteString(client, payload)
		_ = client.Close()
	}()
	data, err := io.ReadAll(server)
	if err != nil || string(data) != payload {
		t.Fatalf("received %d bytes (%v), want %d", len(data), err, len(payload))
	}
	if server.LocalAddr().Network() != "npipe" || !strings.Contains(server.RemoteAddr().String(), "procctl-") {
		t.Fatalf("address = %s %s", server.LocalAddr().Network(), server.RemoteAddr())
	}
}

// 读写时限各自独立，到期返回 os.ErrDeadlineExceeded，清除后连接仍可使用。
func TestPipeConnDeadlines(t *testing.T) {
	server, client := pipePair(t)
	if err := server.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 8)
	started := time.Now()
	if _, err := server.Read(buffer); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed < 50*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("read returned after %s", elapsed)
	}
	if _, err := server.Read(buffer); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read past the deadline = %v", err)
	}
	// 读时限已过不影响写。
	if _, err := server.Write([]byte("ok")); err != nil {
		t.Fatalf("write after a read deadline: %v", err)
	}
	if n, err := client.Read(buffer); err != nil || string(buffer[:n]) != "ok" {
		t.Fatalf("client read %q, %v", buffer[:n], err)
	}
	if err := client.SetWriteDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("write past the deadline = %v", err)
	}
	if err := errors.Join(server.SetDeadline(time.Time{}), client.SetDeadline(time.Time{})); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte("again")); err != nil {
		t.Fatal(err)
	}
	if n, err := server.Read(buffer); err != nil || string(buffer[:n]) != "again" {
		t.Fatalf("server read %q, %v", buffer[:n], err)
	}
}

func TestPipeConnCloseUnblocksReader(t *testing.T) {
	server, _ := pipePair(t)
	result := make(chan error, 1)
	go func() {
		_, err := server.Read(make([]byte, 1))
		result <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("read = %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close left the reader blocked")
	}
	if err := server.Close(); err != nil {
		t.Fatalf("second Close = %v", err)
	}
	now := time.Now()
	for name, err := range map[string]error{
		"write":            func() error { _, err := server.Write([]byte("x")); return err }(),
		"SetDeadline":      server.SetDeadline(now),
		"SetReadDeadline":  server.SetReadDeadline(now),
		"SetWriteDeadline": server.SetWriteDeadline(now),
	} {
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("%s after Close = %v, want net.ErrClosed", name, err)
		}
	}
}

func TestPipeListenerClose(t *testing.T) {
	listener, _, err := listen(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if listener.Addr().Network() != "npipe" {
		t.Fatalf("network = %s", listener.Addr().Network())
	}
	result := make(chan error, 1)
	go func() {
		_, err := listener.Accept()
		result <- err
	}()
	time.Sleep(50 * time.Millisecond)
	if err := errors.Join(listener.Close(), listener.Close()); err != nil {
		t.Fatal(err)
	}
	if err := <-result; !errors.Is(err, net.ErrClosed) {
		t.Fatalf("pending Accept = %v, want net.ErrClosed", err)
	}
	if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept after Close = %v, want net.ErrClosed", err)
	}
}

func TestDialHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := dial(ctx, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("dial = %v, want context.Canceled", err)
	}
}

func TestRemainingTimeout(t *testing.T) {
	if got := remainingTimeoutMs(time.Time{}); got != windows.INFINITE {
		t.Errorf("no deadline = %d, want INFINITE", got)
	}
	if got := remainingTimeoutMs(time.Now().Add(-time.Second)); got != 0 {
		t.Errorf("past deadline = %d, want 0", got)
	}
	if got := remainingTimeoutMs(time.Now().Add(time.Second)); got == 0 || got > 1000 {
		t.Errorf("one second = %d ms", got)
	}
	// 超出 32 位毫秒数的时限不能绕回成很短的等待，也不能变成无限等待。
	if got := remainingTimeoutMs(time.Now().Add(100 * 24 * time.Hour)); got != windows.INFINITE-1 {
		t.Errorf("very long deadline = %d, want %d", got, uint32(windows.INFINITE-1))
	}
}
