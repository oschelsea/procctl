package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveEnvVar(t *testing.T) {
	t.Setenv("TEST_PLACEHOLDER_KEY", "hello")
	r := NewPlaceholderResolver()
	got, err := r.Resolve("${TEST_PLACEHOLDER_KEY}")
	if err != nil {
		t.Fatal(err)
	}
	if got != "hello" {
		t.Fatalf("got %q, want %q", got, "hello")
	}
}

func TestResolveDefaultValue(t *testing.T) {
	r := NewPlaceholderResolver()
	got, err := r.Resolve("${NON_EXISTENT_KEY:defaultValue}")
	if err != nil {
		t.Fatal(err)
	}
	if got != "defaultValue" {
		t.Fatalf("got %q, want %q", got, "defaultValue")
	}
}

func TestResolveUnknownKeyReturnsError(t *testing.T) {
	r := NewPlaceholderResolver()
	if _, err := r.Resolve("${NON_EXISTENT_KEY_WITHOUT_DEFAULT}"); err == nil {
		t.Fatal("expected error for unknown key without default")
	}
}

func TestResolveLatestSemanticVersion(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"app-1.2.3.jar", "app-1.2.10.jar", "app-2.0.0.jar", "other-9.9.9.jar"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	r := NewPlaceholderResolver()
	got, err := r.ResolveLatestSemanticVersion("app-${LATEST_SEMANTIC_VERSION}.jar", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "app-2.0.0.jar" {
		t.Fatalf("got %q, want %q", got, "app-2.0.0.jar")
	}
}

func TestResolveLatestSemanticVersionWithSubdir(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "libs")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "web-1.0.0.jar"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "web-1.5.0.jar"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	r := NewPlaceholderResolver()
	got, err := r.ResolveLatestSemanticVersion("libs/web-${LATEST_SEMANTIC_VERSION}.jar", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != "libs/web-1.5.0.jar" {
		t.Fatalf("got %q, want %q", got, "libs/web-1.5.0.jar")
	}
}
