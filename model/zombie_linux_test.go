package model

import (
	"os/exec"
	"testing"
	"time"
)

// 已经退出、尚未回收的子进程仍能接收信号，但不能算作仍在运行。
func TestZombieIsNotAlive(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	pid := cmd.Process.Pid
	for deadline := time.Now().Add(5 * time.Second); !IsZombie(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("exited child %d is not reported as a zombie", pid)
		}
	}
	if IsPidAlive(pid) {
		t.Errorf("zombie %d is reported as alive", pid)
	}
	_ = cmd.Wait()
	if IsZombie(pid) {
		t.Errorf("reaped child %d is still reported as a zombie", pid)
	}
}
