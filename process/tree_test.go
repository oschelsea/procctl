package process

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitTreeGoneReturnsWhenTreeExits(t *testing.T) {
	var alive atomic.Bool
	alive.Store(true)
	time.AfterFunc(150*time.Millisecond, func() { alive.Store(false) })
	start := time.Now()
	if !waitTreeGone(context.Background(), alive.Load, 10*time.Second) {
		t.Fatal("waitTreeGone = false, want true once the tree exited")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waitTreeGone kept waiting after the tree exited: %s", elapsed)
	}
}

func TestWaitTreeGoneHonorsGrace(t *testing.T) {
	start := time.Now()
	if waitTreeGone(context.Background(), func() bool { return true }, 300*time.Millisecond) {
		t.Fatal("waitTreeGone = true for a tree that never exits")
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("waitTreeGone returned after %s, want about 300ms", elapsed)
	}
}

func TestWaitTreeGoneStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if waitTreeGone(ctx, func() bool { return true }, time.Hour) {
		t.Fatal("waitTreeGone = true for a tree that never exits")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waitTreeGone ignored cancellation: %s", elapsed)
	}
}

func contextDoneWithin(ctx context.Context, timeout time.Duration) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(timeout):
		return false
	}
}

// 主进程仍存活时 ctx 被取消（控制器关闭、兜底强杀、终止超时）：必须立刻放弃优雅等待。
func TestTreeWaitContextCancelsImmediatelyWhileLeaderAlive(t *testing.T) {
	handle := &ProcessHandle{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	treeCtx, stop := treeWaitContext(ctx, handle, time.Hour)
	defer stop()
	if contextDoneWithin(treeCtx, 50*time.Millisecond) {
		t.Fatal("tree wait context canceled before the parent context")
	}
	cancel()
	if !contextDoneWithin(treeCtx, time.Second) {
		t.Fatal("tree wait context did not follow parent cancellation while the leader is alive")
	}
}

// 主进程已退出（Supervisor 随即取消 ctx）：残留子进程要保留收尾窗口，不能被立刻强杀。
func TestTreeWaitContextKeepsLeftoverWindowAfterLeaderExit(t *testing.T) {
	handle := &ProcessHandle{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	treeCtx, stop := treeWaitContext(ctx, handle, 400*time.Millisecond)
	defer stop()
	close(handle.done)
	cancel()
	if contextDoneWithin(treeCtx, 200*time.Millisecond) {
		t.Fatal("leftover children lost their grace window right after the leader exited")
	}
	if !contextDoneWithin(treeCtx, 2*time.Second) {
		t.Fatal("tree wait context never expired after the leftover window")
	}
}

func TestTreeWaitContextStopReleasesWaiter(t *testing.T) {
	handle := &ProcessHandle{done: make(chan struct{})}
	treeCtx, stop := treeWaitContext(context.Background(), handle, time.Hour)
	stop()
	if !contextDoneWithin(treeCtx, time.Second) {
		t.Fatal("stop did not cancel the tree wait context")
	}
}
