//go:build !windows

package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// RunService 非 Windows 平台不提供 Windows 服务模式；systemd 直接使用 --daemon 作为前台入口。
func RunService(configFile, workdir string) int {
	fmt.Fprintln(os.Stderr, "当前平台不支持 --service；Linux 请使用 install 注册 systemd 服务，unit 内部以 --daemon 运行")
	return 1
}

// systemdUnitDir install 写入 unit 文件的目录。
const systemdUnitDir = "/etc/systemd/system"

// LookupRegistration 查询 workdir（为空时取当前目录）是否已通过 install 登记为 systemd 服务。
// 只读取 unit 文件，不需要 root 权限；无法确认时返回 false。
func LookupRegistration(workdir string) (Registration, bool) {
	if runtime.GOOS != "linux" {
		return Registration{}, false
	}
	absDir, err := resolveProductDir(workdir)
	if err != nil {
		return Registration{}, false
	}
	serviceName, err := findOwnService(absDir, systemdOwner(systemdUnitDir))
	if err != nil {
		return Registration{}, false
	}
	return Registration{
		Name:        serviceName,
		StartHint:   "systemctl start " + serviceName,
		StopHint:    "systemctl stop " + serviceName,
		RestartHint: "systemctl restart " + serviceName,
	}, true
}

// systemdOwner 从 unitDir 中的 unit 文件查询服务登记的产品目录。
func systemdOwner(unitDir string) serviceOwner {
	return func(name string) (string, bool, error) {
		unit, err := os.ReadFile(filepath.Join(unitDir, name+".service"))
		if os.IsNotExist(err) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		dir, _ := systemdUnitWorkingDirectory(string(unit))
		return dir, true, nil
	}
}

// RunInstallOperation 安装 Linux systemd 开机自启服务（需要 root 权限）。
func RunInstallOperation(configFile, workdir string) int {
	if runtime.GOOS != "linux" {
		fmt.Fprintln(os.Stderr, "当前平台不支持 install（仅支持 Windows 服务或 Linux systemd）")
		return 1
	}

	dir := workdir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法获取产品目录:", err)
		return 1
	}
	absConfig, err := filepath.Abs(configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法获取配置文件路径:", err)
		return 1
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}
	if dirInfo, statErr := os.Stat(absDir); statErr != nil || !dirInfo.IsDir() {
		fmt.Fprintln(os.Stderr, "错误：产品目录不存在或不是目录:", absDir)
		return 1
	}
	if cfgInfo, statErr := os.Stat(absConfig); statErr != nil || cfgInfo.IsDir() {
		fmt.Fprintln(os.Stderr, "错误：配置文件不存在或不是有效文件:", absConfig)
		return 1
	}
	if strings.ContainsAny(absDir, "\r\n") || strings.ContainsAny(absConfig, "\r\n") || strings.ContainsAny(exe, "\r\n") {
		fmt.Fprintln(os.Stderr, "错误：路径中不能包含换行符")
		return 1
	}

	serviceName := productServiceName(absDir)
	unitPath := filepath.Join(systemdUnitDir, serviceName+".service")
	if existing, err := findOwnService(absDir, systemdOwner(systemdUnitDir)); err == nil {
		fmt.Printf("服务已存在: %s\n", existing)
		return 1
	} else if !errors.Is(err, errServiceNotFound) {
		fmt.Fprintln(os.Stderr, "错误：无法使用服务名 "+serviceName+":", err)
		return 1
	}
	// 失效的符号链接读不到内容，但名字同样已被占用。
	if _, err := os.Lstat(unitPath); err == nil {
		fmt.Printf("服务已存在: %s\n", serviceName)
		return 1
	}
	unit := buildSystemdUnit(absDir, exe, absConfig)

	if err := os.WriteFile(unitPath, []byte(unit), 0644); err != nil {
		fmt.Fprintln(os.Stderr, "错误：写入 systemd unit 失败（需要 root 权限）:", err)
		return 1
	}

	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "错误：systemctl daemon-reload 失败: %v\n%s\n", err, out)
		_ = os.Remove(unitPath)
		return 1
	}
	if out, err := exec.Command("systemctl", "enable", serviceName).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "错误：systemctl enable 失败: %v\n%s\n", err, out)
		_ = os.Remove(unitPath)
		return 1
	}

	fmt.Printf("已安装开机自启服务: %s\n", serviceName)
	fmt.Printf("产品目录: %s\n", absDir)
	fmt.Printf("配置文件: %s\n", absConfig)
	fmt.Println("可使用以下命令启动/停止/查询服务：")
	fmt.Printf("  systemctl start %s\n", serviceName)
	fmt.Printf("  systemctl stop %s\n", serviceName)
	fmt.Printf("  systemctl status %s\n", serviceName)
	return 0
}

// enabledInSystemd 报告 unitDir 中是否留有启用 serviceName 的链接，不论它指向的 unit 文件是否还在。
func enabledInSystemd(unitDir, serviceName string) bool {
	links, _ := filepath.Glob(filepath.Join(unitDir, "*.wants", serviceName+".service"))
	return len(links) > 0
}

// RunUninstallOperation 卸载 Linux systemd 开机自启服务（需要 root 权限）。
func RunUninstallOperation(workdir string) int {
	if runtime.GOOS != "linux" {
		fmt.Fprintln(os.Stderr, "当前平台不支持 uninstall（仅支持 Windows 服务或 Linux systemd）")
		return 1
	}

	dir := workdir
	if dir == "" {
		if wd, err := os.Getwd(); err == nil {
			dir = wd
		}
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法获取产品目录:", err)
		return 1
	}

	// 只卸载登记给本目录的服务：另一个同名目录的产品会使用同一个服务名。
	serviceName, err := findOwnService(absDir, systemdOwner(systemdUnitDir))
	if name := productServiceName(absDir); errors.Is(err, errServiceNotFound) && enabledInSystemd(systemdUnitDir, name) {
		// unit 文件已不在，但上次卸载中断留下了启用状态：仍执行一遍清理它。
		serviceName = name
	} else if err != nil {
		fmt.Fprintln(os.Stderr, "错误：未卸载任何服务:", err)
		return 1
	}
	unitPath := filepath.Join(systemdUnitDir, serviceName+".service")

	if out, err := exec.Command("systemctl", "disable", "--now", serviceName).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "警告：systemctl disable --now 未完全成功: %v\n%s\n", err, out)
	}
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "错误：删除 systemd unit 失败:", err)
		return 1
	}
	_ = exec.Command("systemctl", "daemon-reload").Run()

	fmt.Printf("已卸载开机自启服务: %s\n", serviceName)
	return 0
}
