package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateDetectsCycle(t *testing.T) {
	v := NewConfigValidator()
	cfg := &ControllerConfig{
		Processes: []*ProcessConfig{
			{Name: "a", Command: "echo"},
			{Name: "b", Command: "echo"},
		},
	}
	cfg.Processes[0].Dependencies = []string{"b"}
	cfg.Processes[1].Dependencies = []string{"a"}
	for _, p := range cfg.Processes {
		p.ApplyDefaults()
	}
	if err := v.Validate(cfg); err == nil {
		t.Fatal("expected cycle detection error")
	}
}

func TestValidateMissingDependency(t *testing.T) {
	v := NewConfigValidator()
	cfg := &ControllerConfig{
		Processes: []*ProcessConfig{
			{Name: "a", Command: "echo"},
		},
	}
	cfg.Processes[0].Dependencies = []string{"nonexistent"}
	cfg.Processes[0].ApplyDefaults()
	if err := v.Validate(cfg); err == nil {
		t.Fatal("expected missing dependency error")
	}
}

func TestLoadConfigWithPlaceholders(t *testing.T) {
	t.Setenv("MY_PORT", "9090")

	dir := t.TempDir()
	path := filepath.Join(dir, "processes.yml")
	content := `
processes:
  - name: test
    command: "echo"
    args: [ "port=${MY_PORT}" ]
    healthCheckPort: ${MY_PORT}
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	loader := NewConfigLoader()
	cfg, err := loader.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Processes) != 1 {
		t.Fatalf("expected 1 process, got %d", len(cfg.Processes))
	}
	p := cfg.Processes[0]
	if p.HealthCheckPort != 9090 {
		t.Fatalf("healthCheckPort = %d, want 9090", p.HealthCheckPort)
	}
	if len(p.Args) != 1 || p.Args[0] != "port=9090" {
		t.Fatalf("args = %v, want [port=9090]", p.Args)
	}
}
