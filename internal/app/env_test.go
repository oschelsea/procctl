package app

import (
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
	t.Run("set", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "custom")
		t.Setenv("LOGGING_DIR", dir)
		SetupLogging()
		if logWriter == nil || logWriter.dir != dir {
			t.Fatalf("logWriter.dir = %v, want %q", logWriter.dir, dir)
		}
	})
	t.Run("default", func(t *testing.T) {
		t.Setenv("LOGGING_DIR", "")
		SetupLogging()
		if logWriter == nil || logWriter.dir != "logs" {
			t.Fatalf("logWriter.dir = %v, want %q", logWriter.dir, "logs")
		}
	})
}