//go:build !windows

package control

import (
	"os"
	"testing"
)

// denyRead 使当前用户打不开 path。
func denyRead(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	if file, err := os.Open(path); err == nil {
		_ = file.Close()
		t.Skip("root 不受文件权限的限制")
	}
}
