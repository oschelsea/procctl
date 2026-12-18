package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadNestedConfig(t *testing.T) {
	base := t.TempDir()
	content := `
version: 2
processes:
  - name: api
    displayName: API
    exec:
      command: server
      args: [--listen, ":8080"]
      workingDirectory: apps/api
      environment:
        MODE: production
    restart:
      policy: always
      maxAttempts: 4
      initialDelay: 1500ms
      maxDelay: 20s
      multiplier: 1.5
      jitter: 0.1
      resetAfter: 1m
    health:
      type: http
      address: 127.0.0.1:8080
      path: /health
      initialDelay: 500
      interval: 2s
      timeout: 750ms
      failureThreshold: 2
    shutdown:
      timeout: 3s
    output:
      redirect: true
      stdoutFile: logs/out.log
      stderrFile: logs/err.log
`

	cfg, err := NewConfigLoader().loadConfigAt(content, base)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != CurrentVersion || len(cfg.Specs) != 1 {
		t.Fatalf("unexpected config: version=%d specs=%d", cfg.Version, len(cfg.Specs))
	}
	spec := cfg.Specs[0]
	wantWorkDir := filepath.Join(base, "apps", "api")
	if spec.Exec.WorkingDir != wantWorkDir {
		t.Fatalf("working dir = %q, want %q", spec.Exec.WorkingDir, wantWorkDir)
	}
	if spec.Restart.Policy != RestartAlways || spec.Restart.InitialDelay != 1500*time.Millisecond || spec.Restart.MaxDelay != 20*time.Second {
		t.Fatalf("restart config not normalized: %+v", spec.Restart)
	}
	if spec.Health.Type != HealthHTTP || spec.Health.InitialDelay != 500*time.Millisecond || spec.Health.Timeout != 750*time.Millisecond {
		t.Fatalf("health config not normalized: %+v", spec.Health)
	}
	if spec.Shutdown.Timeout != 3*time.Second {
		t.Fatalf("shutdown timeout = %s", spec.Shutdown.Timeout)
	}
	if spec.Output.StdoutFile != filepath.Join(wantWorkDir, "logs", "out.log") {
		t.Fatalf("stdout path = %q", spec.Output.StdoutFile)
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	_, err := NewConfigLoader().loadConfigAt(`
version: 2
processes:
  - name: api
    exec:
      command: server
      typoField: true
`, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "typoField") {
		t.Fatalf("expected strict unknown-field error, got %v", err)
	}
}

func TestLoadRejectsMissingVersion(t *testing.T) {
	_, err := NewConfigLoader().loadConfigAt(`
processes:
  - name: legacy
    command: server
`, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("expected missing version error, got %v", err)
	}
}

func TestLoadRejectsUnsupportedVersion(t *testing.T) {
	_, err := NewConfigLoader().loadConfigAt(`
version: 1
processes:
  - name: legacy
    command: server
`, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "不支持的配置版本") {
		t.Fatalf("expected unsupported version error, got %v", err)
	}
}

func TestLoadRejectsInvalidRuntimeBounds(t *testing.T) {
	tests := []struct {
		name  string
		extra string
	}{
		{name: "restart policy", extra: "restart:\n      policy: sometimes"},
		{name: "negative reset", extra: "restart:\n      resetAfter: -1s"},
		{name: "invalid jitter", extra: "restart:\n      jitter: 1"},
		{name: "health type", extra: "health:\n      type: process\n      address: 127.0.0.1:80"},
		{name: "health interval", extra: "health:\n      type: tcp\n      address: 127.0.0.1:80\n      interval: 0"},
		{name: "shutdown timeout", extra: "shutdown:\n      timeout: 0"},
		{name: "initialDelay exceeds maxDelay", extra: "restart:\n      initialDelay: 10s\n      maxDelay: 5s"},
		{name: "http health empty host", extra: "health:\n      type: http\n      address: ':8080'"},
		{name: "blank cleanup keyword", extra: "cleanup:\n      commandLineKeywords: ['   ']"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			content := "version: 2\nprocesses:\n  - name: api\n    exec:\n      command: server\n    " + tt.extra + "\n"
			if _, err := NewConfigLoader().loadConfigAt(content, t.TempDir()); err == nil {
				t.Fatalf("expected invalid config error for:\n%s", content)
			}
		})
	}
}

func TestYAMLDurationRejectsOverflow(t *testing.T) {
	content := `
version: 2
processes:
  - name: api
    exec:
      command: server
    restart:
      initialDelay: 9223372036854775807
`
	if _, err := NewConfigLoader().loadConfigAt(content, t.TempDir()); err == nil {
		t.Fatal("expected duration overflow error")
	}
}

func TestRepositoryExampleConfigLoads(t *testing.T) {
	cfg, err := NewConfigLoader().LoadFromFile(filepath.Join("..", "processes.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != CurrentVersion || len(cfg.Specs) == 0 {
		t.Fatalf("unexpected example config: version=%d specs=%d", cfg.Version, len(cfg.Specs))
	}
}

func TestWorkingDirectoryLatestSemanticVersionAndAbsoluteCommand(t *testing.T) {
	base := t.TempDir()
	verDir := filepath.Join(base, "app-2.3.0")
	if err := os.MkdirAll(verDir, 0755); err != nil {
		t.Fatal(err)
	}
	absCmd := filepath.Join(t.TempDir(), "tool.exe")
	if err := os.WriteFile(absCmd, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	content := `
version: 2
processes:
  - name: api
    exec:
      command: ` + absCmd + `
      workingDirectory: app-${LATEST_SEMANTIC_VERSION}
`
	cfg, err := NewConfigLoader().loadConfigAt(content, base)
	if err != nil {
		t.Fatal(err)
	}
	spec := cfg.Specs[0]
	if spec.Exec.WorkingDir != verDir {
		t.Fatalf("workingDir = %q, want %q", spec.Exec.WorkingDir, verDir)
	}
	if spec.Exec.Command != absCmd {
		t.Fatalf("command = %q, want %q", spec.Exec.Command, absCmd)
	}
}
