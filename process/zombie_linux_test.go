package process

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"procctl/model"
)

// 1 号进程不回收孤儿的容器中，已退出的子进程会一直以僵尸形态留在进程组里：它们仍能接收信号，
// 但停止流程不能把它们当成还在运行，否则会等满优雅时长，再报告“未能终止”。
func TestZombiesDoNotKeepProcessGroupAlive(t *testing.T) {
	leader := exec.Command("true")
	leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leader.Start(); err != nil {
		t.Skip(err)
	}
	pid := leader.Process.Pid
	member := newTreeMember(pid)
	defer func() { _ = leader.Wait() }() // 在此之前不回收，使它保持僵尸状态
	for deadline := time.Now().Add(5 * time.Second); !model.IsZombie(pid); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("child %d did not become a zombie", pid)
		}
	}
	if !signalable(-pid) {
		t.Fatal("test setup: the group of a zombie should still accept signals")
	}
	if member.createTime == 0 {
		t.Error("the create time of a zombie must stay readable: an instance may exit right after it starts")
	}
	if targetAlive(-pid) || targetAlive(pid) || member.alive() || (treeMember{pid: pid}).alive() {
		t.Error("a zombie is reported as running")
	}
	begin := time.Now()
	terminateProcessTree(testCtx(t, waitLimit), member, 10*time.Second)
	if elapsed := time.Since(begin); elapsed > 3*time.Second {
		t.Errorf("terminating a group of zombies took %s", elapsed)
	}

	// 组里还有正常运行的成员时，仍按存活处理，残留成员也只包含它。
	sleeper := exec.Command("sleep", "60")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pid}
	if err := sleeper.Start(); err != nil {
		t.Skip(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	if !targetAlive(-pid) {
		t.Error("a group with a running member is reported as gone")
	}
	members := collectLeftoverMembers(pid, member.createTime)
	if len(members) != 1 || members[0].pid != sleeper.Process.Pid {
		t.Errorf("leftovers = %+v, want only %d", members, sleeper.Process.Pid)
	}
}
