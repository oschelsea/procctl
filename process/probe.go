package process

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	"procctl/config"
)

const maxHealthResponseLineBytes = 8192

// maxEchoedStatusLineRunes 错误信息中回显对端状态行的长度上限。
// 探测错误会进入 lastError、状态快照和日志，不能把对端发来的几 KB 内容原样带进去。
const maxEchoedStatusLineRunes = 120

// abbreviate 把 text 截断到最多 limit 个字符，被截断时以省略号结尾。
func abbreviate(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "..."
}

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
	// 状态行还没读完连接就出错（超时、被对端重置）：报告真实的 I/O 错误，不能拿半截内容去解析，
	// 否则只发出 "HTTP/1.0 200" 就卡住的服务会被判为健康。
	// 对端正常关闭（EOF）而状态行末尾没有换行的情况仍按完整状态行处理。
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("读取 HTTP 健康检查响应失败: %w", err)
	}
	parts := strings.Fields(statusLine)
	// 端口上可能是另一种协议的服务，它的应答第二段碰巧是 2xx（如 "QUEUE 250 ready"）时不能判为健康。
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return fmt.Errorf("无效 HTTP 状态行: %q", abbreviate(strings.TrimSpace(statusLine), maxEchoedStatusLineRunes))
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
