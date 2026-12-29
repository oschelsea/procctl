package app

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

// stop、restart 等命令通过短暂占用实例锁来判断控制器是否在运行，恰好此时启动的控制器要等它让出；
// 一直被占用时才是真的已有实例在运行。
func TestAcquireInstanceLock(t *testing.T) {
	dir := t.TempDir()
	probe := flock.New(filepath.Join(dir, LockFileName))
	hold := func() {
		t.Helper()
		if locked, err := probe.TryLock(); err != nil || !locked {
			t.Fatalf("test setup: %v, %v", locked, err)
		}
	}
	if instanceLockWait > 100*time.Millisecond {
		t.Errorf("a controller that lost the race waits %s: it would take over once the winner is stopped", instanceLockWait)
	}
	previous := instanceLockWait
	t.Cleanup(func() { instanceLockWait = previous })
	instanceLockWait = time.Second // 给定时器留出余量，测试不受机器负载影响
	hold()
	begin := time.Now()
	if lock, err := AcquireInstanceLock(dir); !errors.Is(err, ErrInstanceRunning) || lock != nil {
		t.Fatalf("lock held by another instance: %v, %v", lock, err)
	}
	if elapsed := time.Since(begin); elapsed < instanceLockWait/2 || elapsed > instanceLockWait+3*time.Second {
		t.Errorf("gave up after %s, want about %s", elapsed, instanceLockWait)
	}

	time.AfterFunc(instanceLockWait/5, func() { _ = probe.Unlock() })
	lock, err := AcquireInstanceLock(dir)
	if err != nil {
		t.Fatalf("a momentary probe was taken for a running instance: %v", err)
	}
	if locked, _ := probe.TryLock(); locked {
		t.Error("the lock is not held after AcquireInstanceLock succeeded")
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	hold()
	_ = probe.Unlock()

	if _, err := AcquireInstanceLock(filepath.Join(dir, "missing")); err == nil || errors.Is(err, ErrInstanceRunning) {
		t.Errorf("unusable data directory = %v, want the underlying error", err)
	}
}
