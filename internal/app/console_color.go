package app

import (
	"io"
	"strings"
	"sync"
)

// ansiColorWriter 仅给 slog 文本日志中的 level 字段着色，避免污染日志消息和日志文件。
type ansiColorWriter struct {
	mu      sync.Mutex
	writer  io.Writer
	enabled bool
}

func newANSIColorWriter(writer io.Writer, enabled bool) io.Writer {
	if !enabled {
		return writer
	}
	return &ansiColorWriter{writer: writer, enabled: true}
}

func (w *ansiColorWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.enabled {
		return w.writer.Write(p)
	}
	colored := []byte(colorizeSlogLine(string(p)))
	n, err := w.writer.Write(colored)
	if err != nil {
		return 0, err
	}
	if n != len(colored) {
		return 0, io.ErrShortWrite
	}
	// 对调用方而言，原始日志内容已完整消费；着色产生的额外字节不计入 n。
	return len(p), nil
}

// colorizeSlogLine 为标准 slog.TextHandler 输出的 level 值添加 ANSI 颜色。
func colorizeSlogLine(line string) string {
	const levelKey = "level="
	start := strings.Index(line, levelKey)
	if start < 0 {
		return line
	}
	start += len(levelKey)
	end := start
	for end < len(line) && line[end] != ' ' && line[end] != '\n' && line[end] != '\r' {
		end++
	}
	level := line[start:end]
	color := ""
	switch {
	case strings.HasPrefix(level, "DEBUG"):
		color = "\x1b[36m" // 青色
	case strings.HasPrefix(level, "INFO"):
		color = "\x1b[32m" // 绿色
	case strings.HasPrefix(level, "WARN"):
		color = "\x1b[33m" // 黄色
	case strings.HasPrefix(level, "ERROR"):
		color = "\x1b[31m" // 红色
	default:
		return line
	}
	return line[:start] + color + level + "\x1b[0m" + line[end:]
}
