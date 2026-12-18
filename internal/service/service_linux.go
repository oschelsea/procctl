//go:build !windows

package service

import (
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
	unitPath := filepath.Join("/etc/systemd/system", serviceName+".service")
	if _, err := os.Lstat(unitPath); err == nil {
		fmt.Printf("服务已存在: %s\n", serviceName)
		return 1
	}
	unit := fmt.Sprintf(`[Unit]
Description=procctl product controller: %s
After=network.target

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s %s --daemon
Restart=on-failure
RestartSec=5
# 日志：控制器日志写入 logs/procctl.log；标准输出/错误由 systemd 收集到 journald
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
`, escapeSystemdSpecifier(absDir), escapeSystemdSpecifier(absDir), quoteSystemdExecArg(exe), quoteSystemdExecArg(absConfig))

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

	serviceName := productServiceName(absDir)
	unitPath := filepath.Join("/etc/systemd/system", serviceName+".service")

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

// escapeSystemdSpecifier 将 systemd unit 值中的 "%" 转义为 "%%"，避免触发 specifier 展开。
func escapeSystemdSpecifier(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}

// quoteSystemdExecArg 为 systemd ExecStart 参数转义反斜杠、双引号和百分号。
func quoteSystemdExecArg(arg string) string {
	escaped := strings.ReplaceAll(arg, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = escapeSystemdSpecifier(escaped)
	return `"` + escaped + `"`
}
