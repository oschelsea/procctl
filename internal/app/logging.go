package app

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// sizeRollingWriter 按文件大小滚动的日志写入器。
// 行为与 Java 版 logback FixedWindowRollingPolicy 一致：
// 当前文件达到 maxSize 后，将 .1 ~ .maxFiles 依次后移，当前文件变为 .1，并新建当前文件。
type sizeRollingWriter struct {
	dir      string
	baseName string
	maxSize  int64
	maxFiles int

	mu              sync.Mutex
	file            *os.File
	size            int64
	warned          bool
	closed          bool
	rolloverRetryAt time.Time
}

// newSizeRollingWriter 创建滚动日志写入器。
func newSizeRollingWriter(dir, baseName string, maxSize int64, maxFiles int) *sizeRollingWriter {
	return &sizeRollingWriter{dir: dir, baseName: baseName, maxSize: maxSize, maxFiles: maxFiles}
}

// Write 实现 io.Writer。写入失败时降级为丢弃日志，并仅在首次失败时向 stderr 提示，
// 避免日志文件异常导致整个控制器无法运行。
func (w *sizeRollingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return len(p), nil
	}
	if w.file == nil {
		if err := w.open(); err != nil {
			w.warnOnce("无法打开日志文件", err)
			return len(p), nil
		}
	}
	if w.size+int64(len(p)) > w.maxSize && (w.rolloverRetryAt.IsZero() || !time.Now().Before(w.rolloverRetryAt)) {
		if err := w.rollover(); err != nil {
			w.warnOnce("日志文件滚动失败", err)
			w.rolloverRetryAt = time.Now().Add(time.Minute)
			// 滚动失败（例如文件被外部短暂占用）后尽量恢复当前日志文件继续写入，避免后续全部丢失
			if w.file == nil {
				if openErr := w.open(); openErr != nil {
					return len(p), nil
				}
			}
		} else {
			w.rolloverRetryAt = time.Time{}
		}
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *sizeRollingWriter) open() error {
	if err := os.MkdirAll(w.dir, 0755); err != nil {
		return err
	}
	path := filepath.Join(w.dir, w.baseName+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.size = st.Size()
	return nil
}

func (w *sizeRollingWriter) rollover() error {
	if err := w.file.Close(); err != nil {
		return err
	}
	w.file = nil

	// 删除最旧的归档文件
	oldest := filepath.Join(w.dir, fmt.Sprintf("%s.%d.log", w.baseName, w.maxFiles))
	if _, err := os.Stat(oldest); err == nil {
		if err := os.Remove(oldest); err != nil {
			return err
		}
	}

	// 依次后移归档文件：.maxFiles-1 -> .maxFiles, ..., .1 -> .2
	for i := w.maxFiles - 1; i >= 1; i-- {
		src := filepath.Join(w.dir, fmt.Sprintf("%s.%d.log", w.baseName, i))
		dst := filepath.Join(w.dir, fmt.Sprintf("%s.%d.log", w.baseName, i+1))
		if _, err := os.Stat(src); err == nil {
			if err := os.Rename(src, dst); err != nil {
				return err
			}
		}
	}

	// 当前文件变为 .1
	active := filepath.Join(w.dir, w.baseName+".log")
	if err := os.Rename(active, filepath.Join(w.dir, w.baseName+".1.log")); err != nil {
		return err
	}
	return w.open()
}

func (w *sizeRollingWriter) warnOnce(action string, err error) {
	if w.warned {
		return
	}
	w.warned = true
	fmt.Fprintf(os.Stderr, "警告：%s: %v\n", action, err)
}

// Close 关闭当前日志文件，并标记为已关闭防止后续延迟日志重开句柄。
func (w *sizeRollingWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file != nil {
		err := w.file.Close()
		w.file = nil
		return err
	}
	return nil
}

var (
	logWriterMu sync.Mutex
	logWriter   *sizeRollingWriter
)

// SetupLogging 配置日志输出：同时输出到控制台（stderr）和文件（默认 logs/procctl.log）。
// 控制台日志走 stderr，避免与交互式命令行的 stdout 输出互相干扰。
// 可重复调用：每次重建写入器（重新读取环境变量），并关闭上一轮的日志文件避免句柄泄漏。
func SetupLogging() {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	// Windows 控制台启用 ANSI 后，仅控制台 stderr 日志着色；文件日志始终保持纯文本。
	consoleWriter := newANSIColorWriter(os.Stderr, enableConsoleColor(os.Stderr))
	consoleHandler := slog.NewTextHandler(consoleWriter, opts)

	// 日志目录由环境变量 LOGGING_DIR 指定，默认为 logs。
	logDir := os.Getenv("LOGGING_DIR")
	if logDir == "" {
		logDir = "logs"
	}

	logWriterMu.Lock()
	if logWriter != nil {
		_ = logWriter.Close()
	}
	logWriter = newSizeRollingWriter(logDir, "procctl", 32*1024*1024, 20)
	fileHandler := slog.NewTextHandler(logWriter, opts)
	logWriterMu.Unlock()

	slog.SetDefault(slog.New(slog.NewMultiHandler(consoleHandler, fileHandler)))
}

// CloseLogWriter 关闭日志文件句柄。
func CloseLogWriter() {
	logWriterMu.Lock()
	w := logWriter
	logWriter = nil
	logWriterMu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}
