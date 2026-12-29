package app

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gofrs/flock"
)

func TestSizeRollingWriter(t *testing.T) {
	dir := t.TempDir()
	w := newSizeRollingWriter(dir, "test", 100, 3)

	// 写入 5 个 80 字节的块，应触发 4 次滚动
	for i := 0; i < 5; i++ {
		line := fmt.Sprintf("%02d-%s\n", i, string(make([]byte, 76)))
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("写入失败: %v", err)
		}
	}

	if err := w.Close(); err != nil {
		t.Fatalf("关闭日志写入器失败: %v", err)
	}

	// 当前文件应包含最后一块
	current, err := os.ReadFile(filepath.Join(dir, "test.log"))
	if err != nil {
		t.Fatalf("读取当前日志失败: %v", err)
	}
	if len(current) != 80 {
		t.Errorf("当前文件长度 = %d, 期望 80", len(current))
	}

	// 归档文件应为 .1/.2/.3，最旧的 .4 应被删除
	for i := 1; i <= 3; i++ {
		p := filepath.Join(dir, fmt.Sprintf("test.%d.log", i))
		if _, err := os.Stat(p); err != nil {
			t.Errorf("归档文件 %s 不存在: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "test.4.log")); !os.IsNotExist(err) {
		t.Error("最旧的归档文件 test.4.log 应已被删除")
	}
}

func TestSizeRollingWriterDoesNotReopenAfterClose(t *testing.T) {
	dir := t.TempDir()
	w := newSizeRollingWriter(dir, "closed", 1024, 2)
	if _, err := w.Write([]byte("before close\n")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("after close\n")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "closed.log"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "before close\n" {
		t.Fatalf("closed writer reopened or appended data: %q", string(data))
	}
}

func TestSetupLoggingConcurrentSafe(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() {
		CloseLogWriter()
		slog.SetDefault(prevLogger)
	})
	t.Setenv("LOGGING_DIR", t.TempDir())

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			SetupLogging()
			slog.Info("concurrent log line")
			CloseLogWriter()
		}()
	}
	wg.Wait()
}

// 命令行操作与后台控制器写同一个日志文件：命令行一侧不能滚动，也不能长期占着文件句柄，
// 否则控制器滚动时在 Windows 上会因文件被占用而失败、在 Unix 上会把日志写进已归档的文件。
func TestSharedLogWriterNeverRotatesAndFollowsRotation(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "procctl.log")
	archived := filepath.Join(dir, "procctl.1.log")

	// 控制器一侧：很小的滚动阈值，先写满一行。
	controller := newSizeRollingWriter(dir, "procctl", 64, 3)
	defer controller.Close()
	if _, err := controller.Write([]byte(strings.Repeat("c", 60) + "\n")); err != nil {
		t.Fatal(err)
	}

	client := newSharedLogWriter(dir, "procctl")
	defer client.Close()
	if _, err := client.Write([]byte(strings.Repeat("x", 200) + "\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(archived); err == nil {
		t.Fatal("command-line writer rotated the controller's log file")
	}

	// 控制器随后滚动：命令行进程没有占用文件，滚动必须成功。
	if _, err := controller.Write([]byte("controller after rollover\n")); err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(archived)
	if err != nil {
		t.Fatalf("controller could not rotate while a command-line writer was alive: %v", err)
	}
	if !strings.Contains(string(old), strings.Repeat("x", 200)) {
		t.Fatalf("archived file lost the command-line output: %q", old)
	}

	// 滚动之后命令行进程的输出落在新的当前文件里，而不是已归档的文件。
	if _, err := client.Write([]byte("client after rollover\n")); err != nil {
		t.Fatal(err)
	}
	current, err := os.ReadFile(active)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"controller after rollover", "client after rollover"} {
		if !strings.Contains(string(current), want) {
			t.Fatalf("active log file missing %q: %q", want, current)
		}
	}
	if old, _ = os.ReadFile(archived); strings.Contains(string(old), "client after rollover") {
		t.Fatal("command-line output was written to the archived file")
	}
}

// 只有取得实例锁、确实成为控制器的进程才能滚动日志：同一目录下误启动的第二个控制器若先行滚动，
// 正在运行的控制器就会继续写进已被改名的归档。
func TestOnlyInstanceOwnerRotatesTheLog(t *testing.T) {
	OwnLogFile() // 尚未配置日志输出时不起作用
	t.Setenv("LOGGING_DIR", t.TempDir())
	previous := slog.Default()
	t.Cleanup(func() {
		CloseLogWriter()
		slog.SetDefault(previous)
	})
	shared := func() bool {
		logWriterMu.Lock()
		defer logWriterMu.Unlock()
		return logWriter != nil && logWriter.shared
	}
	dir := t.TempDir()
	lock := flock.New(filepath.Join(dir, LockFileName))
	if locked, err := lock.TryLock(); err != nil || !locked {
		t.Fatal(locked, err)
	}
	SetupLogging()
	if code := RunController("missing.yml", true, dir); code != 1 || !shared() {
		t.Errorf("without the instance lock: exit code %d, shared = %v", code, shared())
	}
	_ = lock.Unlock()
	if code := RunController("missing.yml", true, dir); code != 1 || shared() {
		t.Errorf("with the instance lock: exit code %d, shared = %v", code, shared())
	}
	SetupLogging()
	if !shared() {
		t.Error("SetupLogging must not claim the log file")
	}
}

// 滚动时关闭旧文件可能报错（如磁盘写满时延迟写入失败）。句柄此时已经失效，必须重新打开，不能丢掉之后的全部日志。
func TestLoggingContinuesAfterFailedClose(t *testing.T) {
	dir := t.TempDir()
	w := newSizeRollingWriter(dir, "app", 10, 2)
	t.Cleanup(func() { _ = w.Close() })
	if _, err := w.Write([]byte("123456789\n")); err != nil {
		t.Fatal(err)
	}
	_ = w.file.Close() // 使滚动时的 Close 报错
	for _, line := range []string{"second\n", "third\n"} {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Errorf("write %q: %v", line, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "app.log"))
	if err != nil || !strings.Contains(string(data), "second\nthird\n") {
		t.Errorf("app.log = %q, %v", data, err)
	}
}
