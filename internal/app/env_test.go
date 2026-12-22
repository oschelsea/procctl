package app

import (
	"log/slog"
	"path/filepath"
	"testing"
)

func TestDataDirEnv(t *testing.T) {
	t.Run("set", func(t *testing.T) {
		t.Setenv("DATA_DIR", "custom")
		if got := DataDir(); got != "custom" {
			t.Fatalf("DataDir() = %q, want %q", got, "custom")
		}
	})
	t.Run("default", func(t *testing.T) {
		t.Setenv("DATA_DIR", "")
		if got := DataDir(); got != "data" {
			t.Fatalf("DataDir() = %q, want %q", got, "data")
		}
	})
}

func TestSetupLoggingLoggingDirEnv(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() {
		CloseLogWriter()
		slog.SetDefault(prevLogger)
	})

	t.Run("set", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "custom")
		t.Setenv("LOGGING_DIR", dir)
		SetupLogging()
		logWriterMu.Lock()
		got := logWriter
		logWriterMu.Unlock()
		if got == nil || got.dir != dir {
			t.Fatalf("logWriter.dir = %v, want %q", got, dir)
		}
	})
	t.Run("default", func(t *testing.T) {
		// 切换到临时目录，避免在源码树下生成 internal/app/logs/procctl.log
		t.Chdir(t.TempDir())
		t.Setenv("LOGGING_DIR", "")
		SetupLogging()
		logWriterMu.Lock()
		got := logWriter
		logWriterMu.Unlock()
		if got == nil || got.dir != "logs" {
			t.Fatalf("logWriter.dir = %v, want %q", got, "logs")
		}
	})
}
