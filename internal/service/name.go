// Package service 实现开机自启服务注册/运行/卸载（Windows 服务与 Linux systemd）。
package service

import (
	"path/filepath"
	"strings"
)

const serviceNamePrefix = "procctl-"

// productServiceName 根据产品根目录生成唯一的服务名。
// 服务名由目录名清理后拼接，供 Windows 服务与 Linux systemd unit 使用。
func productServiceName(dir string) string {
	if dir == "" {
		dir = "."
	}
	abs, err := filepath.Abs(dir)
	if err == nil {
		dir = abs
	}
	base := strings.ToLower(strings.TrimSpace(filepath.Base(filepath.Clean(dir))))
	base = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, base)
	base = strings.Trim(base, "-_")
	if base == "" {
		base = "product"
	}
	return serviceNamePrefix + base
}
