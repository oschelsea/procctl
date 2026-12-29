package model

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// TestPidHelperProcess 不是真正的测试：作为子进程运行时等待标准输入关闭后退出。
func TestPidHelperProcess(t *testing.T) {
	if os.Getenv("GO_MODEL_HELPER") == "1" {
		_, _ = os.Stdin.Read(make([]byte, 1))
		os.Exit(0)
	}
}

func TestIsPidAliveFollowsProcessLifetime(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=TestPidHelperProcess")
	cmd.Env = append(os.Environ(), "GO_MODEL_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if !IsPidAlive(pid) {
		t.Fatalf("running process %d reported as gone", pid)
	}
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); IsPidAlive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("exited process %d still reported as alive", pid)
		}
	}
}
