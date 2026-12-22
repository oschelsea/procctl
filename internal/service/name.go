// Package service 实现开机自启服务注册/运行/卸载（Windows 服务与 Linux systemd）。
package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const serviceNamePrefix = "procctl-"

// Registration 描述产品目录已登记的开机自启服务。
type Registration struct {
	// Name 服务名。
	Name string
	// StartHint、RestartHint 通过服务管理器启动、重启该服务的命令，用于提示用户。
	StartHint   string
	RestartHint string
}

// resolveProductDir 返回产品根目录的绝对路径；workdir 为空时取当前工作目录。
func resolveProductDir(workdir string) (string, error) {
	dir := workdir
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	return filepath.Abs(filepath.Clean(dir))
}

// sameProductDir 判断两个路径是否指向同一个产品目录。
// 服务名只由目录名生成，不同父路径下的同名目录会得到相同的服务名，
// 因此判断“本目录是否已登记为服务”时必须再比对服务登记的产品目录。
func sameProductDir(left, right string) bool {
	left, right = canonicalDir(left), canonicalDir(right)
	if left == "" || right == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func canonicalDir(dir string) string {
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return filepath.Clean(dir)
}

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
