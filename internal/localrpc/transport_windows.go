//go:build windows

package localrpc

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func pipePath(dataDir string) string {
	abs, _ := filepath.Abs(dataDir)
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(abs))))
	return fmt.Sprintf(`\\.\pipe\procctl-%x`, sum[:8])
}

type pipeListener struct {
	name   string
	sa     *windows.SecurityAttributes
	mu     sync.Mutex
	closed bool
	active windows.Handle
}

func listen(dataDir string) (net.Listener, func(), error) {
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;OW)")
	if err != nil {
		return nil, nil, err
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	listener := &pipeListener{name: pipePath(dataDir), sa: sa, active: windows.InvalidHandle}
	return listener, func() {}, nil
}

func (l *pipeListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	name, err := windows.UTF16PtrFromString(l.name)
	if err != nil {
		l.mu.Unlock()
		return nil, err
	}
	handle, err := windows.CreateNamedPipe(
		name,
		windows.PIPE_ACCESS_DUPLEX,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		255,
		64*1024,
		64*1024,
		0,
		l.sa,
	)
	if err != nil {
		l.mu.Unlock()
		return nil, err
	}
	l.active = handle
	l.mu.Unlock()

	err = windows.ConnectNamedPipe(handle, nil)
	if err != nil && err != windows.ERROR_PIPE_CONNECTED {
		_ = windows.CloseHandle(handle)
		l.clearActive(handle)
		return nil, err
	}
	l.clearActive(handle)
	return newPipeConn(handle, l.name), nil
}

func (l *pipeListener) clearActive(handle windows.Handle) {
	l.mu.Lock()
	if l.active == handle {
		l.active = windows.InvalidHandle
	}
	l.mu.Unlock()
}

func (l *pipeListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	activeHandle := l.active
	l.mu.Unlock()

	// 用一次本地连接唤醒阻塞中的 ConnectNamedPipe。
	woken := false
	name, err := windows.UTF16PtrFromString(l.name)
	if err == nil {
		if handle, openErr := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, 0, 0); openErr == nil {
			_ = windows.CloseHandle(handle)
			woken = true
		}
	}

	// 后备：虚拟连接失败时直接关闭正在等待的 pipe handle，强制唤醒 ConnectNamedPipe
	if !woken && activeHandle != windows.InvalidHandle {
		_ = windows.CloseHandle(activeHandle)
	}

	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr(l.name) }

func dial(ctx context.Context, dataDir string) (net.Conn, error) {
	name := pipePath(dataDir)
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	for {
		handle, err := windows.CreateFile(
			namePtr,
			windows.GENERIC_READ|windows.GENERIC_WRITE,
			0,
			nil,
			windows.OPEN_EXISTING,
			0,
			0,
		)
		if err == nil {
			return newPipeConn(handle, name), nil
		}
		if err != windows.ERROR_PIPE_BUSY && err != windows.ERROR_FILE_NOT_FOUND {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

type pipeConn struct {
	file   *os.File
	addr   pipeAddr
	mu     sync.Mutex
	timer  *time.Timer
	closed bool
}

func newPipeConn(handle windows.Handle, name string) *pipeConn {
	return &pipeConn{file: os.NewFile(uintptr(handle), name), addr: pipeAddr(name)}
}

func (c *pipeConn) Read(p []byte) (int, error)  { return c.file.Read(p) }
func (c *pipeConn) Write(p []byte) (int, error) { return c.file.Write(p) }
func (c *pipeConn) Close() error {
	c.mu.Lock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.closed = true
	c.mu.Unlock()
	return c.file.Close()
}
func (c *pipeConn) LocalAddr() net.Addr  { return c.addr }
func (c *pipeConn) RemoteAddr() net.Addr { return c.addr }
func (c *pipeConn) SetDeadline(deadline time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	if deadline.IsZero() {
		c.timer = nil
		return nil
	}
	delay := time.Until(deadline)
	if delay < 0 {
		delay = 0
	}
	c.timer = time.AfterFunc(delay, func() {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.closed = true
		c.mu.Unlock()
		_ = c.file.Close()
	})
	return nil
}
func (c *pipeConn) SetReadDeadline(deadline time.Time) error  { return c.SetDeadline(deadline) }
func (c *pipeConn) SetWriteDeadline(deadline time.Time) error { return c.SetDeadline(deadline) }

type pipeAddr string

func (a pipeAddr) Network() string { return "npipe" }
func (a pipeAddr) String() string  { return string(a) }
