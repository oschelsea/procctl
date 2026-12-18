package process

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"procctl/config"
)

const maxHealthResponseLineBytes = 8192

type HealthProber interface {
	Probe(ctx context.Context, spec config.HealthSpec) error
}

type NetworkHealthProber struct{}

func NewNetworkHealthProber() *NetworkHealthProber { return &NetworkHealthProber{} }

func (p *NetworkHealthProber) Probe(ctx context.Context, spec config.HealthSpec) error {
	if spec.Type == config.HealthDisabled {
		return nil
	}
	dialer := net.Dialer{Timeout: spec.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", spec.Address)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(spec.Timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	if spec.Type == config.HealthTCP {
		return nil
	}
	host, _, err := net.SplitHostPort(spec.Address)
	if err != nil || strings.TrimSpace(host) == "" {
		return fmt.Errorf("HTTP 健康检查地址缺少有效主机名: %q", spec.Address)
	}
	path := spec.Path
	if strings.ContainsAny(path, "\r\n") {
		return fmt.Errorf("HTTP 健康检查路径包含非法换行符")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	hostHeader := spec.Address
	request := "GET " + path + " HTTP/1.0\r\nHost: " + hostHeader + "\r\nUser-Agent: procctl\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		return err
	}
	// 限制状态行读取字节数，防止对端发送超长无换行流导致内存暴涨
	limited := io.LimitReader(conn, maxHealthResponseLineBytes)
	statusLine, err := bufio.NewReader(limited).ReadString('\n')
	if err != nil && len(statusLine) == 0 {
		return err
	}
	if len(statusLine) >= maxHealthResponseLineBytes && !strings.HasSuffix(statusLine, "\n") {
		return fmt.Errorf("HTTP 健康检查响应状态行过长")
	}
	parts := strings.Fields(statusLine)
	if len(parts) < 2 {
		return fmt.Errorf("无效 HTTP 状态行: %q", strings.TrimSpace(statusLine))
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		return fmt.Errorf("无效 HTTP 状态码: %w", err)
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("HTTP 健康检查返回 %d", code)
	}
	return nil
}
