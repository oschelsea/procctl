//go:build windows

package localrpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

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

// smallFrames、largeFrames 在 depth 层递归之下执行 fn。两者栈帧大小不同，组合起来可以细粒度地调整 fn 运行时
// goroutine 栈的占用量；层数足够多时必然迫使栈增长、整体搬到新地址。
//
//go:noinline
func smallFrames(depth int, fn func()) byte {
	var frame [16]byte
	frame[depth%len(frame)] = byte(depth)
	if depth == 0 {
		fn()
		return frame[0]
	}
	return smallFrames(depth-1, fn) + frame[1]
}

//go:noinline
func largeFrames(depth int, fn func()) byte {
	var frame [32]byte
	frame[depth%len(frame)] = byte(depth)
	if depth == 0 {
		fn()
		return frame[0]
	}
	return largeFrames(depth-1, fn) + frame[1]
}

// I/O 挂起期间 goroutine 的栈可能增长并整体搬走，而内核一直握着提交时的地址，直到完成才回写。
// 因此交给内核的状态与缓冲区都不能随栈移动。
func TestOverlappedStateDoesNotMoveWithTheStack(t *testing.T) {
	done := make(chan struct{})
	go func() { // 新 goroutine 的栈很小，递归必然触发搬移
		defer close(done)
		buffer := make([]byte, 8)
		op, err := newOverlappedOp(buffer)
		if err != nil {
			t.Error(err)
			return
		}
		defer op.release()
		state, data := uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(&buffer[0]))
		smallFrames(10_000, func() {})
		if uintptr(unsafe.Pointer(op)) != state || uintptr(unsafe.Pointer(&buffer[0])) != data {
			t.Error("memory handed to the kernel moved together with the goroutine stack")
		}
	}()
	<-done
}

// 用真实的管道读取验证同一件事：在不同的栈占用量下挂起读取，其中总有一些会在挂起之后触发栈增长。
// 状态若在栈上，读取会得到错误的长度，或报告“I/O 尚未完成”。
func TestPipeReadSurvivesStackGrowth(t *testing.T) {
	server, client := pipePair(t)
	conn := server.(*pipeConn)
	for outer := range 4 {
		for inner := range 150 {
			result := make(chan string, 1)
			buffer := make([]byte, 8)
			go func() {
				largeFrames(outer, func() {
					smallFrames(inner, func() {
						_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
						n, err := conn.Read(buffer)
						result <- fmt.Sprintf("%q %v", buffer[:n], err)
					})
				})
			}()
			time.Sleep(time.Millisecond) // 等读取挂起
			if _, err := client.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			if got := <-result; got != `"ping" <nil>` {
				t.Fatalf("stack depth %d/%d: read %s", outer, inner, got)
			}
		}
	}
}

// 管道名可由数据目录推算，控制器未运行时本机其他用户能抢先创建它。应答会决定 restart 启动什么，
// 因此只接受可能是控制器运行身份的创建者。
func TestDialRejectsPipeOfAnotherUser(t *testing.T) {
	called := false
	dir := serve(t, func(context.Context, Request) Response { called = true; return Response{OK: true} })
	guests, err := windows.CreateWellKnownSid(windows.WinBuiltinGuestsSid)
	if err != nil {
		t.Fatal(err)
	}
	previous := pipeOwner
	defer func() { pipeOwner = previous }()
	for name, tc := range map[string]struct {
		owner *windows.SID
		err   error
	}{"another user": {guests, nil}, "unknown": {nil, nil}, "unreadable": {nil, windows.ERROR_ACCESS_DENIED}} {
		pipeOwner = func(windows.Handle) (*windows.SID, error) { return tc.owner, tc.err }
		if response, err := Call(testContext(t, 5*time.Second), dir, Request{Method: "status"}); err == nil || !strings.Contains(err.Error(), "拒绝连接") {
			t.Errorf("%s: response = %+v, %v", name, response, err)
		}
	}
	if called {
		t.Error("a request was sent to an untrusted server")
	}
	pipeOwner = previous
	if response, err := Call(testContext(t, 5*time.Second), dir, Request{Method: "status"}); err != nil || !response.OK {
		t.Errorf("own pipe: %+v, %v", response, err)
	}
}

func TestTrustedPipeOwner(t *testing.T) {
	sid := func(text string) *windows.SID {
		t.Helper()
		value, err := windows.StringToSid(text)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	const installer = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464" // TrustedInstaller，系统目录的所有者
	data := t.TempDir()
	for _, tc := range []struct {
		name  string
		owner *windows.SID
		dir   string
		want  bool
	}{
		{"system", sid("S-1-5-18"), data, true},
		{"administrators", sid("S-1-5-32-544"), data, true},
		{"current user", user.User.Sid, filepath.Join(data, "missing"), true},
		{"guests", sid("S-1-5-32-546"), data, false},
		{"everyone", sid("S-1-1-0"), data, false},
		{"another account", sid(installer), data, false},
		{"owner of the data directory", sid(installer), os.Getenv("SystemRoot"), true},
	} {
		if got := trustedPipeOwner(tc.owner, tc.dir); got != tc.want {
			t.Errorf("%s: trusted = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// 经由目录联接访问同一个产品时连接的必须是同一个控制器：实例锁认的是文件本身，管道名若不同，
// 就会看到控制器在运行却没有响应。
func TestPipePathFollowsJunctions(t *testing.T) {
	dir := serve(t, func(context.Context, Request) Response { return Response{OK: true} })
	link := filepath.Join(t.TempDir(), "link")
	if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, dir).CombinedOutput(); err != nil {
		t.Skipf("无法创建目录联接: %v %s", err, output)
	}
	if response, err := Call(testContext(t, 5*time.Second), link, Request{Method: "ping"}); err != nil || !response.OK {
		t.Errorf("through a junction: %+v, %v", response, err)
	}
}

// 控制器以其他身份运行（例如登记为系统服务后以 LocalSystem 运行）时，普通用户打不开它的管道。
// 客户端必须把这种失败报告为“权限不足”（errors.Is(err, fs.ErrPermission)）：
// 上层据此区分“控制器未运行”与“控制器在运行但无权连接”，两者的处置完全不同。
func TestDialReportsPermissionDeniedForInaccessiblePipe(t *testing.T) {
	if user, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		t.Skip("以 LocalSystem 运行时无法构造一个自己打不开的管道")
	}
	dir := t.TempDir()
	name, err := pipePath(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 只允许 LocalSystem 访问：与服务模式下非管理员用户面对的访问控制等价。
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)")
	if err != nil {
		t.Fatal(err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	handle, err := createNamedPipeInstance(name, sa, true)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)

	started := time.Now()
	response, err := Call(testContext(t, 5*time.Second), dir, Request{Method: "ping"})
	if err == nil {
		t.Fatalf("连接了无权访问的管道: %+v", response)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v（%T），应可识别为 fs.ErrPermission", err, err)
	}
	// 权限不足不会自行恢复，不应重试到调用方的超时。
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Errorf("用了 %s 才报告权限不足", elapsed)
	}
}
