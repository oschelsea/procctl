// Package service 实现开机自启服务注册/运行/卸载（Windows 服务与 Linux systemd）。
package service

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
)

const serviceNamePrefix = "procctl-"

// Registration 描述产品目录已登记的开机自启服务。
type Registration struct {
	// Name 服务名。
	Name string
	// StartHint、StopHint、RestartHint 通过服务管理器启动、停止、重启该服务的命令，用于提示用户。
	StartHint   string
	StopHint    string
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

// productServiceName 根据产品根目录的目录名生成服务名，供 Windows 服务与 Linux systemd unit 使用。
//
// 服务名只保留小写字母、数字、连字符与下划线，其余字符替换为连字符。中文等非 ASCII 字符替换后
// 无法区分（目录名全为中文时什么都不剩），因此目录名含有这类字符时追加它的摘要，
// 使不同的目录名得到不同的服务名。
func productServiceName(dir string) string {
	base := productBaseName(dir)
	name := asciiServiceName(base)
	if strings.ContainsFunc(base, func(r rune) bool { return r > unicode.MaxASCII }) {
		name += fmt.Sprintf("-%x", sha256.Sum256([]byte(base)))[:9]
	}
	return name
}

// productServiceNames 返回 dir 可能登记过的服务名：当前规则生成的名字在前，
// 其后是早期版本使用的名字（不含摘要），使早期安装的服务仍能被识别和卸载。
func productServiceNames(dir string) []string {
	names := []string{productServiceName(dir)}
	if legacy := asciiServiceName(productBaseName(dir)); legacy != names[0] {
		names = append(names, legacy)
	}
	return names
}

func productBaseName(dir string) string {
	if dir == "" {
		dir = "."
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return strings.ToLower(strings.TrimSpace(filepath.Base(filepath.Clean(dir))))
}

func asciiServiceName(base string) string {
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

// serviceOwner 查询名为 name 的服务登记的产品目录。exists 为 false 表示没有这个服务；
// 服务存在但看不出产品目录（不是由 install 登记的）时 dir 为空。
type serviceOwner func(name string) (dir string, exists bool, err error)

// errServiceNotFound 表示 dir 对应的服务名没有被登记。
var errServiceNotFound = errors.New("服务不存在")

// findOwnService 返回登记给 absDir 的服务名。不同父路径下的同名目录共用一个服务名，
// 因此名字相同还不够，服务登记的产品目录必须就是 absDir；否则返回的错误说明原因。
func findOwnService(absDir string, owner serviceOwner) (string, error) {
	var result error
	for i, name := range productServiceNames(absDir) {
		dir, exists, err := owner(name)
		switch {
		case err != nil:
			err = fmt.Errorf("读取服务 %s 的登记信息失败: %w", name, err)
		case !exists:
			err = fmt.Errorf("%w: %s", errServiceNotFound, name)
		case sameProductDir(dir, absDir):
			return name, nil
		case dir == "":
			err = fmt.Errorf("服务 %s 不是由 procctl install 登记的，无法确认它属于产品目录 %s", name, absDir)
		default:
			err = fmt.Errorf("服务 %s 登记的产品目录是 %s，不是 %s", name, dir, absDir)
		}
		// 以当前规则的名字的结果为准；早期名字被别的产品占用与本目录无关。
		if i == 0 {
			result = err
		}
	}
	return "", result
}
