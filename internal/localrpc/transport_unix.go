//go:build !windows

package localrpc

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

func socketPath(dataDir string) string { return filepath.Join(dataDir, "procctl.sock") }

func listen(dataDir string) (net.Listener, func(), error) {
	path := socketPath(dataDir)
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
	var dialer net.Dialer
	return dialer.DialContext(ctx, "unix", socketPath(dataDir))
}
