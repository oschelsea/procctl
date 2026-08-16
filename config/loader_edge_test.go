package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLoadConfigEmptyProcessEntryReturnsError 验证空的进程条目返回友好错误而不是 panic。
func TestLoadConfigEmptyProcessEntryReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := "version: 2\nprocesses:\n  - name: a\n    exec:\n      command: echo\n  -\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	loader := NewConfigLoader()
	_, err := loader.LoadFromFile(path)
	if err == nil {
		t.Fatal("expected error for empty process entry")
	}
	if !strings.Contains(err.Error(), "空的进程条目") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

// TestPlaceholderInCommentIgnored 验证 YAML 注释中的占位符不会被解析。
func TestPlaceholderInCommentIgnored(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := `
# 注释中的 ${TOTALLY_UNKNOWN_PLACEHOLDER} 不应影响加载
version: 2
processes:
  - name: a
    exec:
      command: echo
      # 另一个注释 ${ANOTHER_UNKNOWN_VAR}
      args: [ "hello" ]
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	loader := NewConfigLoader()
	cfg, err := loader.LoadFromFile(path)
	if err != nil {
		t.Fatalf("comments with placeholders should not break loading: %v", err)
	}
	if len(cfg.Specs) != 1 || cfg.Specs[0].Name != "a" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

// TestDefaultRestartPolicyOnFailure 验证默认重启策略为 on-failure 且各字段有合理默认值。
func TestDefaultRestartPolicyOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := "version: 2\nprocesses:\n  - name: a\n    exec:\n      command: echo\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	loader := NewConfigLoader()
	cfg, err := loader.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	spec := cfg.Specs[0]
	if spec.Restart.Policy != RestartOnFailure || spec.Restart.MaxAttempts != -1 || spec.Restart.InitialDelay != time.Second {
		t.Fatalf("unexpected restart defaults: %+v", spec.Restart)
	}
	if spec.Health.Type != HealthDisabled || spec.Shutdown.Timeout != 5*time.Second {
		t.Fatalf("unexpected health/shutdown defaults: health=%s shutdown=%s", spec.Health.Type, spec.Shutdown.Timeout)
	}
}
