//go:build windows

package localrpc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pipeAbsentGrace 管道不存在时继续重试的时长。
// 管道不存在通常意味着控制器没有运行，应尽快告知调用方，而不是重试到请求超时；
// 保留很短的重试只是为了越过服务端在两次 Accept 之间可能没有任何管道实例的瞬间。
const pipeAbsentGrace = 200 * time.Millisecond

func pipePath(dataDir string) (string, error) {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return "", fmt.Errorf("解析 RPC 数据目录路径失败: %w", err)
	}
	// 同一个目录可能经由目录联接、符号链接或 8.3 短名称访问，它们必须得到同一个管道名：
	// 实例锁认的是文件本身，名称不同时会看到“控制器在运行却没有响应”。目录还不存在时不会有控制器在运行。
	if resolved, err := finalPath(abs); err == nil {
		abs = resolved
	}
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(abs))))
	return fmt.Sprintf(`\\.\pipe\procctl-%x`, sum[:8]), nil
}

// finalPath 返回 path 实际指向的目录的长路径。不使用 filepath.EvalSymlinks：它不解析目录联接。
func finalPath(path string) (string, error) {
	pathPtr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(pathPtr, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	buffer := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], uint32(len(buffer)), 0)
	if err != nil {
		return "", err
	}
	if n >= uint32(len(buffer)) {
		return "", windows.ERROR_INSUFFICIENT_BUFFER
	}
	// 结果总是带 \\?\ 前缀；去掉它，普通目录得到的名称与直接用绝对路径计算时相同。
	resolved := windows.UTF16ToString(buffer[:n])
	if share, ok := strings.CutPrefix(resolved, `\\?\UNC\`); ok {
		return `\\` + share, nil
	}
	return strings.TrimPrefix(resolved, `\\?\`), nil
}

// overlappedOp 是一次重叠 I/O 交给内核的状态。
//
// 请求返回 ERROR_IO_PENDING 后，内核会在完成时才回写这块内存。它不能放在 goroutine 栈上：
// 等待期间栈可能因增长或收缩被整体搬走，内核仍写向原地址，读到的结果是错的，还会破坏已挪作他用的内存。
// windows 包的封装把指针转成 uintptr 传参，编译器看不出它需要逃逸，因此用 runtime.Pinner 固定：
// 对象随之分配在堆上，并在 release 之前既不移动也不回收。
type overlappedOp struct {
	ov          windows.Overlapped
	transferred uint32
	pinner      runtime.Pinner
}

// newOverlappedOp 创建一次重叠 I/O 的状态；buffer 是内核要读写的缓冲区，可以为空。
// 必须在 I/O 完成（或取消并等到取消完成）之后才能调用 release。
func newOverlappedOp(buffer []byte) (*overlappedOp, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	op := &overlappedOp{ov: windows.Overlapped{HEvent: event}}
	op.pinner.Pin(op)
	if len(buffer) > 0 {
		op.pinner.Pin(&buffer[0])
	}
	return op, nil
}

func (op *overlappedOp) release() {
	_ = windows.CloseHandle(op.ov.HEvent)
	op.pinner.Unpin()
}

// result 取出已完成的 I/O 的结果；wait 为 true 时先等它完成。
func (op *overlappedOp) result(handle windows.Handle, wait bool) error {
	return windows.GetOverlappedResult(handle, &op.ov, &op.transferred, wait)
}

// cancel 取消 I/O 并等到内核不再使用这块内存，返回取消生效前 I/O 的最终结果。
func (op *overlappedOp) cancel(handle windows.Handle) error {
	_ = windows.CancelIoEx(handle, &op.ov)
	return op.result(handle, true)
}

type pipeListener struct {
	name           string
	sa             *windows.SecurityAttributes
	closeEvent     windows.Handle
	mu             sync.Mutex
	closed         bool
	firstHandle    windows.Handle
	acceptWg       sync.WaitGroup
	closeOnce      sync.Once
	closeEventOnce sync.Once
}

func listen(dataDir string) (net.Listener, func(), error) {
	name, err := pipePath(dataDir)
	if err != nil {
		return nil, nil, err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;OW)")
	if err != nil {
		return nil, nil, err
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	firstHandle, err := createNamedPipeInstance(name, sa, true)
	if err != nil {
		return nil, nil, fmt.Errorf("创建本机 RPC 管道失败（可能已有活动实例在运行）: %w", err)
	}
	closeEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(firstHandle)
		return nil, nil, fmt.Errorf("创建 RPC 关闭事件失败: %w", err)
	}
	listener := &pipeListener{
		name:        name,
		sa:          sa,
		closeEvent:  closeEvent,
		firstHandle: firstHandle,
	}
	return listener, func() { _ = listener.Close() }, nil
}

func createNamedPipeInstance(name string, sa *windows.SecurityAttributes, first bool) (windows.Handle, error) {
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return windows.InvalidHandle, err
	}
	openMode := uint32(windows.PIPE_ACCESS_DUPLEX | windows.FILE_FLAG_OVERLAPPED)
	if first {
		openMode |= windows.FILE_FLAG_FIRST_PIPE_INSTANCE
	}
	return windows.CreateNamedPipe(
		namePtr,
		openMode,
		// PIPE_REJECT_REMOTE_CLIENTS：本机 RPC 不接受经 SMB 发起的远程连接。
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		255,
		64*1024,
		64*1024,
		0,
		sa,
	)
}

func (l *pipeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	l.acceptWg.Add(1)
	handle := l.firstHandle
	l.firstHandle = windows.InvalidHandle
	l.mu.Unlock()
	defer l.acceptWg.Done()

	if handle == windows.InvalidHandle {
		var err error
		handle, err = createNamedPipeInstance(l.name, l.sa, false)
		if err != nil {
			return nil, err
		}
	}

	op, err := newOverlappedOp(nil)
	if err != nil {
		_ = windows.CloseHandle(handle)
		return nil, err
	}
	defer op.release()

	err = windows.ConnectNamedPipe(handle, &op.ov)
	switch err {
	case nil, windows.ERROR_PIPE_CONNECTED:
		// 已经完成连接
	case windows.ERROR_IO_PENDING:
		res, waitErr := windows.WaitForMultipleObjects([]windows.Handle{op.ov.HEvent, l.closeEvent}, false, windows.INFINITE)
		switch res {
		case windows.WAIT_OBJECT_0:
			if getErr := op.result(handle, false); getErr != nil && getErr != windows.ERROR_PIPE_CONNECTED {
				_ = windows.CloseHandle(handle)
				return nil, getErr
			}
		case windows.WAIT_OBJECT_0 + 1:
			_ = op.cancel(handle)
			_ = windows.CloseHandle(handle)
			return nil, net.ErrClosed
		default:
			_ = op.cancel(handle)
			_ = windows.CloseHandle(handle)
			if waitErr != nil {
				return nil, waitErr
			}
			return nil, fmt.Errorf("等待管道连接失败: waitResult=%d", res)
		}
	default:
		_ = windows.CloseHandle(handle)
		return nil, err
	}

	if l.isClosed() {
		_ = windows.CloseHandle(handle)
		return nil, net.ErrClosed
	}
	return newPipeConn(handle, l.name)
}

func (l *pipeListener) isClosed() bool {
	l.mu.Lock()
	closed := l.closed
	l.mu.Unlock()
	return closed
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		first := l.firstHandle
		l.firstHandle = windows.InvalidHandle
		l.mu.Unlock()

		if first != windows.InvalidHandle {
			_ = windows.CloseHandle(first)
		}
		if l.closeEvent != 0 && l.closeEvent != windows.InvalidHandle {
			_ = windows.SetEvent(l.closeEvent)
		}
	})
	l.acceptWg.Wait()
	l.closeEventOnce.Do(func() {
		if l.closeEvent != 0 && l.closeEvent != windows.InvalidHandle {
			_ = windows.CloseHandle(l.closeEvent)
			l.closeEvent = windows.InvalidHandle
		}
	})
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }

func dial(ctx context.Context, dataDir string) (net.Conn, error) {
	name, err := pipePath(dataDir)
	if err != nil {
		return nil, err
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	// 管道不存在不等于控制器没有运行：前台交互模式不提供 RPC，关闭中的控制器已经停止服务。错误信息因此只说管道。
	var absentSince time.Time
	for {
		handle, err := windows.CreateFile(
			namePtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			// SECURITY_IDENTIFICATION：管道名可由数据目录推算，控制器未运行时可能被本机其他用户抢先创建。
			// 限制模拟级别后，对端即使是冒充的服务端也只能识别调用者身份，不能以其身份执行操作。
			windows.FILE_FLAG_OVERLAPPED|windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION,
			0,
		)
		if err == nil {
			if err := verifyPipeServer(handle, dataDir); err != nil {
				_ = windows.CloseHandle(handle)
				return nil, err
			}
			return newPipeConn(handle, name)
		}
		switch err {
		case windows.ERROR_PIPE_BUSY:
			// 管道存在但暂无空闲实例：控制器在运行，继续等待直到请求超时。
			absentSince = time.Time{}
		case windows.ERROR_FILE_NOT_FOUND:
			if absentSince.IsZero() {
				absentSince = time.Now()
			} else if time.Since(absentSince) >= pipeAbsentGrace {
				return nil, fmt.Errorf("本机 RPC 管道不存在: %w", err)
			}
		default:
			return nil, err
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// pipeOwner 返回管道的所有者，即创建它的用户（以管理员身份运行时通常是 Administrators 组）；测试中可替换。
var pipeOwner = func(handle windows.Handle) (*windows.SID, error) {
	descriptor, err := windows.GetSecurityInfo(handle, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return nil, err
	}
	owner, _, err := descriptor.Owner()
	return owner, err
}

// verifyPipeServer 确认管道确实可能是本产品的控制器创建的。
//
// 管道名可由数据目录推算，且不像文件那样受目录权限保护：控制器未运行时，本机任何用户都能抢先创建它并冒充控制器。
// 应答中的配置文件路径会被 restart 用来启动进程，若不核实，就等于让对方以当前用户（往往是管理员）的身份执行命令。
func verifyPipeServer(handle windows.Handle, dataDir string) error {
	owner, err := pipeOwner(handle)
	if err != nil {
		return fmt.Errorf("无法确认本机 RPC 管道的创建者，拒绝连接: %w", err)
	}
	if owner == nil || !trustedPipeOwner(owner, dataDir) {
		return fmt.Errorf("本机 RPC 管道由其他用户创建（%s），不是本产品的控制器，拒绝连接", accountName(owner))
	}
	return nil
}

// trustedPipeOwner 判断 owner 能否是控制器的运行身份：系统、管理员、当前用户，或在数据目录中拥有文件的用户。
// 最后一类对应以专用账户运行的控制器；能写入数据目录的用户本来就能左右这个产品，信任它不会扩大权限。
func trustedPipeOwner(owner *windows.SID, dataDir string) bool {
	if owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return true
	}
	if user, err := windows.GetCurrentProcessToken().GetTokenUser(); err == nil && owner.Equals(user.User.Sid) {
		return true
	}
	paths := []string{dataDir}
	entries, _ := os.ReadDir(dataDir)
	for _, entry := range entries {
		paths = append(paths, filepath.Join(dataDir, entry.Name()))
	}
	for _, path := range paths {
		descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		if err != nil {
			continue
		}
		if fileOwner, _, err := descriptor.Owner(); err == nil && fileOwner != nil && owner.Equals(fileOwner) {
			return true
		}
	}
	return false
}

func accountName(sid *windows.SID) string {
	if sid == nil {
		return "未知"
	}
	if account, domain, _, err := sid.LookupAccount(""); err == nil {
		return domain + `\` + account
	}
	return sid.String()
}

type pipeConn struct {
	handle        windows.Handle
	closeEvent    windows.Handle
	addr          pipeAddr
	mu            sync.Mutex
	closed        bool
	readDeadline  time.Time
	writeDeadline time.Time
	ioWg          sync.WaitGroup
	closeOnce     sync.Once
}

func newPipeConn(handle windows.Handle, name string) (*pipeConn, error) {
	closeEvent, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		_ = windows.CloseHandle(handle)
		return nil, fmt.Errorf("创建管道连接事件失败: %w", err)
	}
	return &pipeConn{
		handle:     handle,
		closeEvent: closeEvent,
		addr:       pipeAddr(name),
	}, nil
}

func (c *pipeConn) Read(p []byte) (int, error) {
	return c.doOverlappedIO(p, true)
}

func (c *pipeConn) Write(p []byte) (int, error) {
	return c.doOverlappedIO(p, false)
}

func (c *pipeConn) doOverlappedIO(p []byte, isRead bool) (int, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	deadline := c.writeDeadline
	if isRead {
		deadline = c.readDeadline
	}
	if !deadline.IsZero() && !time.Now().Before(deadline) {
		c.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	c.ioWg.Add(1)
	c.mu.Unlock()
	defer c.ioWg.Done()

	op, err := newOverlappedOp(p)
	if err != nil {
		return 0, err
	}
	defer op.release()

	if isRead {
		err = windows.ReadFile(c.handle, p, &op.transferred, &op.ov)
	} else {
		err = windows.WriteFile(c.handle, p, &op.transferred, &op.ov)
	}
	if err == nil {
		return int(op.transferred), nil
	}
	if isRead && err == windows.ERROR_BROKEN_PIPE {
		return 0, io.EOF
	}
	if err != windows.ERROR_IO_PENDING {
		return 0, err
	}

	waitMs := remainingTimeoutMs(deadline)
	res, waitErr := windows.WaitForMultipleObjects([]windows.Handle{op.ov.HEvent, c.closeEvent}, false, waitMs)
	switch {
	case res == windows.WAIT_OBJECT_0:
		getErr := op.result(c.handle, false)
		if getErr == nil {
			return int(op.transferred), nil
		}
		if isRead && getErr == windows.ERROR_BROKEN_PIPE {
			return 0, io.EOF
		}
		if getErr == windows.ERROR_OPERATION_ABORTED && c.isClosed() {
			return 0, net.ErrClosed
		}
		return 0, getErr
	case res == windows.WAIT_OBJECT_0+1:
		_ = op.cancel(c.handle)
		return 0, net.ErrClosed
	case res == uint32(windows.WAIT_TIMEOUT) || waitErr == windows.WAIT_TIMEOUT:
		if op.cancel(c.handle) == nil {
			return int(op.transferred), nil
		}
		return 0, os.ErrDeadlineExceeded
	default:
		_ = op.cancel(c.handle)
		if waitErr != nil {
			return 0, waitErr
		}
		return 0, fmt.Errorf("管道 I/O 等待失败: waitResult=%d", res)
	}
}

func remainingTimeoutMs(deadline time.Time) uint32 {
	if deadline.IsZero() {
		return windows.INFINITE
	}
	rem := time.Until(deadline)
	if rem <= 0 {
		return 0
	}
	ms := rem.Milliseconds()
	if ms > int64(windows.INFINITE-1) {
		return windows.INFINITE - 1
	}
	return uint32(ms)
}

func (c *pipeConn) isClosed() bool {
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	return closed
}

func (c *pipeConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		if c.closeEvent != 0 && c.closeEvent != windows.InvalidHandle {
			_ = windows.SetEvent(c.closeEvent)
		}
		c.ioWg.Wait()
		if c.handle != windows.InvalidHandle {
			closeErr = windows.CloseHandle(c.handle)
			c.handle = windows.InvalidHandle
		}
		if c.closeEvent != 0 && c.closeEvent != windows.InvalidHandle {
			_ = windows.CloseHandle(c.closeEvent)
			c.closeEvent = windows.InvalidHandle
		}
	})
	return closeErr
}

func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }

func (c *pipeConn) SetDeadline(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.readDeadline = deadline
	c.writeDeadline = deadline
	return nil
}

func (c *pipeConn) SetReadDeadline(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.readDeadline = deadline
	return nil
}

func (c *pipeConn) SetWriteDeadline(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	c.writeDeadline = deadline
	return nil
}

type pipeAddr string

func (a pipeAddr) Network() string { return "npipe" }
func (a pipeAddr) String() string  { return string(a) }
