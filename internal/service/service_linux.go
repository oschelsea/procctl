//go:build !windows

package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

	serviceName := productServiceName(absDir)
	unitPath := filepath.Join("/etc/systemd/system", serviceName+".service")
	unit := fmt.Sprintf(`[Unit]
Description=procctl product controller: %s
After=network.target

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%q %q --daemon
Restart=on-failure
RestartSec=5
# 日志：控制器日志写入 logs/procctl.log；标准输出/错误由 systemd 收集到 journald
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
`, absDir, absDir, exe, absConfig)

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
