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

func TestResolveLatestSemanticVersionEdgeCases(t *testing.T) {
	r := NewPlaceholderResolver()

	t.Run("empty_prefix_and_revision_zero", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"1.2.3.0.jar", "1.2.2.9.jar", "1.2.3.0-beta.jar"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := r.ResolveLatestSemanticVersion("${LATEST_SEMANTIC_VERSION}.jar", dir)
		if err != nil {
			t.Fatal(err)
		}
		if got != "1.2.3.0.jar" {
			t.Fatalf("got %q, want 1.2.3.0.jar", got)
		}
	})

	t.Run("prefix_contains_digits", func(t *testing.T) {
		dir := t.TempDir()
		for _, name := range []string{"v2-app-1.0.0.jar", "v2-app-1.1.0.jar"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := r.ResolveLatestSemanticVersion("v2-app-${LATEST_SEMANTIC_VERSION}.jar", dir)
		if err != nil {
			t.Fatal(err)
		}
		if got != "v2-app-1.1.0.jar" {
			t.Fatalf("got %q, want v2-app-1.1.0.jar", got)
		}
	})

	t.Run("absolute_path_preserved", func(t *testing.T) {
		absDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(absDir, "svc-3.1.4.jar"), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		pattern := filepath.Join(absDir, "svc-${LATEST_SEMANTIC_VERSION}.jar")
		got, err := r.ResolveLatestSemanticVersion(pattern, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(absDir, "svc-3.1.4.jar")
		if filepath.FromSlash(got) != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("directory_matching", func(t *testing.T) {
		baseDir := t.TempDir()
		for _, d := range []string{"release-1.0.0", "release-2.1.0"} {
			if err := os.MkdirAll(filepath.Join(baseDir, d), 0755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(baseDir, "release-9.9.9"), []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
		got, err := r.ResolveLatestSemanticVersionDir("release-${LATEST_SEMANTIC_VERSION}", baseDir)
		if err != nil {
			t.Fatal(err)
		}
		if got != "release-2.1.0" {
			t.Fatalf("got %q, want release-2.1.0", got)
		}
	})
}
