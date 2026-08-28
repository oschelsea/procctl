package app

import (
	"bytes"
	"strings"
	"testing"
)

func TestColorizeSlogLine(t *testing.T) {
	line := "time=2026-08-28T00:00:00Z level=ERROR msg=失败\n"
	colored := colorizeSlogLine(line)
	if !strings.Contains(colored, "level=\x1b[31mERROR\x1b[0m") {
		t.Fatalf("错误级别未着红色: %q", colored)
	}
	if !strings.HasSuffix(colored, "msg=失败\n") {
		t.Fatalf("日志其余内容不应被修改: %q", colored)
	}
}

func TestANSIColorWriterReportsOriginalLength(t *testing.T) {
	var output bytes.Buffer
	writer := newANSIColorWriter(&output, true)
	input := []byte("level=INFO msg=ok\n")
	n, err := writer.Write(input)
	if err != nil || n != len(input) {
		t.Fatalf("Write() = (%d, %v)，期望消费原始输入长度 %d", n, err, len(input))
	}
	if !strings.Contains(output.String(), "\x1b[32mINFO\x1b[0m") {
		t.Fatalf("信息级别未着绿色: %q", output.String())
	}
}
