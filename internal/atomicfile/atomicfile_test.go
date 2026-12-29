package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
)

func requireContent(t *testing.T, path, want string) {
	t.Helper()
	if data, err := os.ReadFile(path); err != nil || string(data) != want {
		t.Fatalf("content = %q, %v; want %q", data, err, want)
	}
}

func requireNoTemporaryFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary file was left behind: %v", err)
	}
}

func TestWriteCreatesAndReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, content := range []string{"first, longer content", "second", ""} {
		if err := Write(path, []byte(content)); err != nil {
			t.Fatal(err)
		}
		requireContent(t, path, content)
		requireNoTemporaryFile(t, path)
	}
}

func TestWriteReportsFailure(t *testing.T) {
	dir := t.TempDir()
	if err := Write(filepath.Join(dir, "missing", "state.json"), nil); err == nil {
		t.Error("writing into a missing directory succeeded")
	}
	// 目标是非空目录：改名必然失败，不能留下临时文件。
	target := filepath.Join(dir, "occupied")
	if err := os.MkdirAll(filepath.Join(target, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Write(target, []byte("x")); err == nil {
		t.Error("replacing a directory succeeded")
	}
	requireNoTemporaryFile(t, target)
}
