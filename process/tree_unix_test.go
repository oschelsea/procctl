//go:build !windows

package process

import (
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// 主进程退出后，它留下的子进程不是进程组组长。按登记的 PID 终止它们时必须找到所在的组，
// 直接向 -pid 发信号只会得到 ESRCH，遗留进程会一直占着端口。
func TestTerminateLeftoverThatIsNotGroupLeader(t *testing.T) {
	spec, pidFile := orphanSpec(t, "leftover-in-group")
	handle := startIO(t, spec)
	if !waitLeftoverExit(handle, 10*time.Second) {
		t.Fatal("test setup: the leader should exit on its own")
	}
	child := readChildPid(t, pidFile)
	if group, err := syscall.Getpgid(child); err != nil || group != handle.PID {
		t.Fatalf("test setup: group of the leftover = %d, %v; want %d", group, err, handle.PID)
	}
	leftover := newTreeMember(child)
	if got := signalTarget(leftover); got != -handle.PID {
		t.Fatalf("signal target = %d, want the group of the exited leader (%d)", got, -handle.PID)
	}
	terminateProcessTree(testCtx(t, waitLimit), leftover, 3*time.Second)
	if !waitPidGone(child, 5*time.Second) {
		t.Fatalf("leftover %d is still running", child)
	}
	if got := signalTarget(leftover); got != 0 {
		t.Fatalf("signal target of an exited leftover = %d, want 0", got)
	}
}

func TestSignalTarget(t *testing.T) {
	_, leader := startLeftover(t, "group-leader")
	if got := signalTarget(newTreeMember(leader.PID)); got != -leader.PID {
		t.Errorf("group leader: %d, want %d", got, -leader.PID)
	}
	if created := processCreateTime(leader.PID); created != 0 {
		if got := signalTarget(treeMember{pid: leader.PID, createTime: created - 60_000}); got != 0 {
			t.Errorf("reused PID: %d, want 0", got)
		}
	}
	// 与测试进程同组的子进程：只能对它单独发信号，按组发会终止测试进程自己。
	sibling := exec.Command("sleep", "60")
	if err := sibling.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { _ = sibling.Process.Kill(); _ = sibling.Wait() }()
	if got := signalTarget(newTreeMember(sibling.Process.Pid)); got != sibling.Process.Pid {
		t.Errorf("process in the caller's own group: %d, want %d", got, sibling.Process.Pid)
	}
	if got := signalTarget(treeMember{}); got != 0 {
		t.Errorf("no process: %d, want 0", got)
	}
}
