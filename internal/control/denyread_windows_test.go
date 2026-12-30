package control

import (
	"os"
	"os/exec"
	"testing"
)

// denyRead 使当前用户打不开 path。
func denyRead(t *testing.T, path string) {
	t.Helper()
	if output, err := exec.Command("icacls", path, "/deny", "*S-1-1-0:(R)").CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v\n%s", err, output)
	}
	t.Cleanup(func() { _ = exec.Command("icacls", path, "/reset").Run() })
	if file, err := os.Open(path); err == nil {
		_ = file.Close()
		t.Skip("当前用户不受文件访问控制的限制")
	}
}
