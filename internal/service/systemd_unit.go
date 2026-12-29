package service

import (
	"fmt"
	"os"
	"strings"
	"time"

	"procctl/internal/app"
)

// systemdStopMargin 在控制器优雅关闭预算之外留给 systemd 的余量，覆盖取消启动编排、
// 停止本机 RPC 以及 Supervisor 关闭兜底等不计入 app.ShutdownBudget 的收尾耗时。
const systemdStopMargin = time.Minute

// systemdStopTimeoutSec 返回写入 unit 的 TimeoutStopSec（秒）。
// 必须大于控制器自身的优雅关闭预算，否则有序关闭尚未完成就会被 systemd 强杀。
func systemdStopTimeoutSec() int {
	return int((app.ShutdownBudget + systemdStopMargin).Seconds())
}

// buildSystemdUnit 生成 systemd unit 文件内容。此文件不带平台约束，便于在任意平台上测试。
func buildSystemdUnit(absDir, exe, absConfig string) string {
	return fmt.Sprintf(`[Unit]
Description=procctl product controller: %s
After=network.target

[Service]
Type=simple
WorkingDirectory=%s
ExecStart=%s %s --daemon
Restart=on-failure
RestartSec=5
# 停止：SIGTERM 只发给 procctl 主进程，由它按依赖逆序关闭受管进程并执行 shutdown.command。
# 默认的 control-group 会把 SIGTERM 同时发给 cgroup 内全部进程，使有序关闭与优雅关闭失效。
# procctl 退出后或超过 TimeoutStopSec 时，cgroup 内残留的进程仍会被 SIGKILL 清理。
KillMode=mixed
# 必须大于 procctl 自身的优雅关闭预算，否则关闭尚未完成就会被强杀。
TimeoutStopSec=%d
# 日志：控制器日志写入 logs/procctl.log；标准输出/错误由 systemd 收集到 journald
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
`, escapeSystemdSpecifier(absDir), escapeSystemdSpecifier(absDir), quoteSystemdExecArg(exe),
		escapeSystemdVariable(quoteSystemdExecArg(absConfig)), systemdStopTimeoutSec())
}

// systemdUnitWorkingDirectory 从 unit 文件内容中取出 WorkingDirectory（还原 "%%" 转义）。
// 用于确认某个同名 unit 登记的确实是当前产品目录。
func systemdUnitWorkingDirectory(unit string) (string, bool) {
	for _, line := range strings.Split(unit, "\n") {
		line = strings.TrimSpace(line)
		value, ok := strings.CutPrefix(line, "WorkingDirectory=")
		if !ok {
			continue
		}
		value = strings.ReplaceAll(strings.TrimSpace(value), "%%", "%")
		if value == "" {
			return "", false
		}
		return value, true
	}
	return "", false
}

// escapeSystemdSpecifier 将 systemd unit 值中的 "%" 转义为 "%%"，避免触发 specifier 展开。
func escapeSystemdSpecifier(value string) string {
	return strings.ReplaceAll(value, "%", "%%")
}

// escapeSystemdVariable 将 ExecStart 参数中的 "$" 转义为 "$$"，避免被当作环境变量展开。
// 只用于参数：systemd 不对可执行文件路径做变量展开，转义后反而找不到文件。
func escapeSystemdVariable(value string) string {
	return strings.ReplaceAll(value, "$", "$$")
}

// quoteSystemdExecArg 为 systemd ExecStart 参数转义反斜杠、双引号和百分号。
func quoteSystemdExecArg(arg string) string {
	escaped := strings.ReplaceAll(arg, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = escapeSystemdSpecifier(escaped)
	return `"` + escaped + `"`
}

// removeSystemdUnit 停止并禁用服务，确认它不再运行后删除 unit 文件，返回进程退出码。
// systemctl 执行 systemctl 命令并返回其输出。
func removeSystemdUnit(serviceName, unitPath string, systemctl func(args ...string) ([]byte, error)) int {
	if out, err := systemctl("disable", "--now", serviceName); err != nil {
		// 删掉仍在运行的服务的 unit，控制器就成了无人管理的进程，也无法再用 systemctl 停止它。
		// 已经停下、只是禁用没有完全成功的（unit 文件此前已被删除等），继续清理。
		if state, _ := systemctl("is-active", serviceName); systemdStateRunning(string(state)) {
			fmt.Fprintf(os.Stderr, "错误：服务 %s 未能停止，未删除登记: %v\n%s\n", serviceName, err, out)
			return 1
		}
		fmt.Fprintf(os.Stderr, "警告：systemctl disable --now 未完全成功: %v\n%s\n", err, out)
	}
	if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "错误：删除 systemd unit 失败:", err)
		return 1
	}
	_, _ = systemctl("daemon-reload")

	fmt.Printf("已卸载开机自启服务: %s\n", serviceName)
	return 0
}

// systemdStateRunning 判断 systemctl is-active 输出的状态是否表示服务仍在运行。
// 无法取得状态时（输出是错误信息）按没有运行处理：没有 systemd 的环境中仍要能删除 unit 文件。
func systemdStateRunning(output string) bool {
	switch strings.TrimSpace(output) {
	case "active", "reloading", "refreshing", "activating", "deactivating":
		return true
	}
	return false
}
