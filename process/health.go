package process

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"procctl/model"
)

// HealthChecker 进程健康检查器。
// 为每个进程启动独立的 goroutine 执行周期检查。
type HealthChecker struct {
	processManager *ProcessManager
}

// NewHealthChecker 创建健康检查器。
func NewHealthChecker(pm *ProcessManager) *HealthChecker {
	return &HealthChecker{processManager: pm}
}

// StartProcessHealthCheck 启动指定进程的健康检查。
func (h *HealthChecker) StartProcessHealthCheck(p *model.ManagedProcess) {
	name := p.Config().Name
	h.StopProcessHealthCheck(name)

	p.ResetHealthCheckInfo()
	if !p.IsAlive() {
		return
	}

	initialDelay := time.Duration(p.Config().GetHealthCheckInitialDelay()) * time.Millisecond
	checkInterval := time.Duration(p.Config().GetHealthCheckInterval()) * time.Millisecond

	slog.Info(fmt.Sprintf("启动进程健康检查: %s, 初始延迟: %dms, 检查间隔: %dms",
		name, initialDelay.Milliseconds(), checkInterval.Milliseconds()))

	ctx, cancel := context.WithCancel(context.Background())
	p.SetHealthCheckCancel(cancel)

	go func() {
		timer := time.NewTimer(initialDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		h.performProcessHealthCheck(p)

		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				h.performProcessHealthCheck(p)
			}
		}
	}()
}

// StopProcessHealthCheck 停止指定进程的健康检查。
func (h *HealthChecker) StopProcessHealthCheck(name string) {
	p := h.processManager.GetProcess(name)
	if p == nil {
		return
	}
	if cancel := p.GetHealthCheckCancel(); cancel != nil {
		cancel()
		p.SetHealthCheckCancel(nil)
		slog.Debug("停止进程健康检查: " + name)
	}
}

// Stop 停止所有健康检查。
func (h *HealthChecker) Stop() {
	slog.Info("停止所有进程健康检查")
	for _, p := range h.processManager.GetAllProcesses() {
		if cancel := p.GetHealthCheckCancel(); cancel != nil {
			cancel()
			p.SetHealthCheckCancel(nil)
		}
	}
}

// performProcessHealthCheck 执行单个进程的健康检查。
func (h *HealthChecker) performProcessHealthCheck(p *model.ManagedProcess) {
	name := p.Config().Name

	// 进程正在执行启停操作时跳过。
	// 注意：TryLock 后立即 Unlock 存在 TOCTOU 窗口，但影响有限——
	// 最多导致一次对正在停止的进程执行健康检查，不影响最终状态正确性。
	lock := h.processManager.getProcessLock(name)
	if !lock.TryLock() {
		slog.Debug("进程正在执行启停操作，跳过健康检查: " + name)
		return
	}
	lock.Unlock()

	if p.GetStatus() != model.Running {
		slog.Debug(fmt.Sprintf("进程状态不是运行中，停止健康检查: %s (状态: %s)", name, p.GetStatus()))
		h.StopProcessHealthCheck(name)
		return
	}
	if !p.IsAlive() {
		return
	}

	if h.isProcessHealthy(p) {
		if p.GetHealthCheckFailCount() > 0 {
			slog.Info(fmt.Sprintf("进程健康检查恢复正常: %s, 重置失败计数: %d -> 0", name, p.GetHealthCheckFailCount()))
			p.ResetHealthCheckFailCount()
		}
		p.SetHealthy(true)
	} else {
		failCount := p.IncrementHealthCheckFailCount()
		slog.Warn(fmt.Sprintf("进程健康检查失败: %s, 连续失败次数: %d, port: %d, path: %s",
			name, failCount, p.Config().HealthCheckPort, p.Config().HealthCheckPath))
		if failCount >= p.Config().GetMaxHealthCheckFailures() {
			slog.Error(fmt.Sprintf("进程标记为不健康: %s, 原因: 健康检查连续失败 %d 次", name, failCount))
			p.SetHealthy(false)
			h.StopProcessHealthCheck(name)
			// 通知自动重启服务即时检查，避免等待轮询周期
			h.processManager.notifyRestart()
		}
	}
}

// isProcessHealthy 检查进程是否健康（端口连通性或 HTTP 服务）。
func (h *HealthChecker) isProcessHealthy(p *model.ManagedProcess) bool {
	cfg := p.Config()
	port := cfg.HealthCheckPort
	if port <= 0 {
		return true
	}
	if strings.TrimSpace(cfg.HealthCheckPath) != "" {
		return h.checkHttpHealth(port, cfg.HealthCheckPath, time.Duration(cfg.GetHealthCheckTimeout())*time.Millisecond)
	}
	return h.checkPortAvailability(port, time.Duration(cfg.GetHealthCheckTimeout())*time.Millisecond)
}

// checkPortAvailability 检查端口是否可连接（使用配置的健康检查超时时间）。
func (h *HealthChecker) checkPortAvailability(port int, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// checkHttpHealth 使用手写的 HTTP/1.0 GET 请求替代 net/http，避免引入 crypto/tls 等
// 重量级依赖，显著减小二进制体积。健康检查仅针对 localhost 的简单
// GET 请求，无需 HTTP 客户端的高级特性。
func (h *HealthChecker) checkHttpHealth(port int, path string, timeout time.Duration) bool {
	urlPath := path
	if !strings.HasPrefix(path, "/") {
		urlPath = "/" + path
	}

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("localhost:%d", port), timeout)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	request := "GET " + urlPath + " HTTP/1.0\r\n" +
		"Host: localhost\r\n" +
		"User-Agent: procctl\r\n" +
		"Connection: close\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		return false
	}

	reader := bufio.NewReader(conn)
	statusLine, err := reader.ReadString('\n')
	if err != nil {
		return false
	}

	// 状态行格式：HTTP/1.0 200 OK
	parts := strings.Fields(statusLine)
	if len(parts) < 2 {
		return false
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		return false
	}
	return code >= 200 && code < 300
}
