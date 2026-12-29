//go:build !windows

package localrpc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// socket 只允许当前用户访问，关闭后文件被移除。
func TestUnixSocketPermissionsAndCleanup(t *testing.T) {
	dir := t.TempDir()
	server, err := StartServer(dir, func(context.Context, Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(socketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0600 {
		t.Errorf("socket mode = %o, want 600", mode)
	}
	if err := server.Close(testContext(t, 5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(socketPath(dir)); !os.IsNotExist(err) {
		t.Errorf("socket file survived close: %v", err)
	}
}

// 上次异常退出留下的 socket 文件没有监听者，新控制器应接管而不是报占用。
func TestUnixStaleSocketIsReplaced(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(socketPath(dir), nil, 0600); err != nil {
		t.Fatal(err)
	}
	server, err := StartServer(dir, func(context.Context, Request) Response { return Response{OK: true} })
	if err != nil {
		t.Fatalf("stale socket was not replaced: %v", err)
	}
	ctx := testContext(t, 5*time.Second)
	defer server.Close(ctx)
	if response, err := Call(ctx, dir, Request{Method: "ping"}); err != nil || !response.OK {
		t.Fatalf("ping = %+v, %v", response, err)
	}
}

// 系统对过长的 socket 路径只报告 invalid argument，要说清原因和办法。
func TestUnixSocketPathTooLong(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 120))
	if _, err := StartServer(dir, func(context.Context, Request) Response { return Response{} }); err == nil || !strings.Contains(err.Error(), "路径过长") {
		t.Errorf("StartServer = %v", err)
	}
	if _, err := Call(testContext(t, time.Second), dir, Request{Method: "ping"}); err == nil || !strings.Contains(err.Error(), "路径过长") {
		t.Errorf("Call = %v", err)
	}
}
