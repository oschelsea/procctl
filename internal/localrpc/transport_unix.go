//go:build !windows

package localrpc

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func socketPath(dataDir string) string { return filepath.Join(dataDir, "procctl.sock") }

// checkSocketPath 检查路径是否超出系统对 Unix socket 的长度限制（Linux 108 字节、macOS 104 字节）。
// 超出时系统只报告 invalid argument，看不出原因。
func checkSocketPath(path string) error {
	if limit := len(syscall.RawSockaddrUnix{}.Path); len(path) >= limit {
		return fmt.Errorf("RPC socket 路径过长（%d 字节，须小于 %d）: %s；请用环境变量 DATA_DIR 指定较短的数据目录，相对路径亦可", len(path), limit, path)
	}
	return nil
}

func listen(dataDir string) (net.Listener, func(), error) {
	path := socketPath(dataDir)
	if err := checkSocketPath(path); err != nil {
		return nil, nil, err
	}
	if _, err := os.Lstat(path); err == nil {
		conn, dialErr := net.DialTimeout("unix", path, 500*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, nil, fmt.Errorf("RPC socket 已被活动实例占用: %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, nil, fmt.Errorf("移除失效 RPC socket 失败: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		_ = os.Remove(path)
		return nil, nil, err
	}
	return listener, func() { _ = os.Remove(path) }, nil
}

func dial(ctx context.Context, dataDir string) (net.Conn, error) {
	path := socketPath(dataDir)
	if err := checkSocketPath(path); err != nil {
		return nil, err
	}
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", path)
}
