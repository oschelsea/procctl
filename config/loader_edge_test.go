package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadConfigEmptyProcessEntryReturnsError 验证空的进程条目返回友好错误而不是 panic。
func TestLoadConfigEmptyProcessEntryReturnsError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := "processes:\n  - name: a\n    command: echo\n  -\n"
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
processes:
  - name: a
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
	if len(cfg.Processes) != 1 || cfg.Processes[0].Name != "a" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

// TestRestartOnNormalExitDefaultFalse 验证 restartOnNormalExit 默认值为 false。
func TestRestartOnNormalExitDefaultFalse(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := "processes:\n  - name: a\n    command: echo\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	loader := NewConfigLoader()
	cfg, err := loader.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Processes[0].IsRestartOnNormalExit() {
		t.Fatal("restartOnNormalExit should default to false")
	}
}
