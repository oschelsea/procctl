package platform

import (
	"os"
	"testing"
)

// TestDetachHelperProcess 不是真正的测试：把收到的参数写入文件后退出。
func TestDetachHelperProcess(t *testing.T) {
	path := os.Getenv("GO_PLATFORM_HELPER_FILE")
	if path == "" {
		return
	}
	if err := os.WriteFile(path, []byte(os.Args[len(os.Args)-1]), 0644); err != nil {
		os.Exit(3)
	}
	os.Exit(0)
}

// 脱离会话的命令必须真的能启动，且带空格的参数（配置文件路径）完整到达。
func TestDetachedCommandRunsWithArguments(t *testing.T) {
	output := t.TempDir() + "/args.txt"
	cmd := NewDetachedCommand(os.Args[0], "-test.run=TestDetachHelperProcess", "--", "my config 配置.yml")
	cmd.Env = append(os.Environ(), "GO_PLATFORM_HELPER_FILE="+output)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(output)
	if err != nil || string(data) != "my config 配置.yml" {
		t.Fatalf("argument = %q, %v", data, err)
	}
}
