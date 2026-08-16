package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadRejectsDependencyCycle(t *testing.T) {
	content := `
version: 2
processes:
  - name: a
    dependencies: [b]
    exec:
      command: echo
  - name: b
    dependencies: [a]
    exec:
      command: echo
`
	if _, err := NewConfigLoader().loadConfigAt(content, t.TempDir()); err == nil {
		t.Fatal("expected cycle detection error")
	}
}

func TestLoadRejectsMissingDependency(t *testing.T) {
	content := `
version: 2
processes:
  - name: a
    dependencies: [nonexistent]
    exec:
      command: echo
`
	if _, err := NewConfigLoader().loadConfigAt(content, t.TempDir()); err == nil {
		t.Fatal("expected missing dependency error")
	}
}

func TestLoadConfigWithPlaceholders(t *testing.T) {
	t.Setenv("MY_PORT", "9090")

	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := `
version: 2
processes:
  - name: test
    exec:
      command: "echo"
      args: [ "port=${MY_PORT}" ]
    health:
      type: tcp
      address: 127.0.0.1:${MY_PORT}
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	loader := NewConfigLoader()
	cfg, err := loader.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Specs) != 1 {
		t.Fatalf("expected 1 process, got %d", len(cfg.Specs))
	}
	spec := cfg.Specs[0]
	if spec.Health.Address != "127.0.0.1:9090" {
		t.Fatalf("health address = %q, want 127.0.0.1:9090", spec.Health.Address)
	}
	if len(spec.Exec.Args) != 1 || spec.Exec.Args[0] != "port=9090" {
		t.Fatalf("args = %v, want [port=9090]", spec.Exec.Args)
	}
}
