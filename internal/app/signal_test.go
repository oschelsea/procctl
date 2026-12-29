package app

import (
	"os"
	"os/signal"
	"slices"
	"syscall"
	"testing"
	"time"
)

// 关闭终端（SIGHUP）与 Ctrl+C 一样要优雅关闭，否则受管进程全部成为无人看管的遗留进程；
// 但用 nohup 启动、SIGHUP 已被忽略时必须保持忽略。
func TestShutdownSignals(t *testing.T) {
	if signals := shutdownSignals(); !slices.Contains(signals, os.Signal(syscall.SIGINT)) || !slices.Contains(signals, os.Signal(syscall.SIGTERM)) {
		t.Errorf("signals = %v", signals)
	}
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("测试自身由 nohup 启动")
	}
	if signals := shutdownSignals(); !slices.Contains(signals, os.Signal(syscall.SIGHUP)) {
		t.Errorf("signals = %v, want SIGHUP included", signals)
	}
	signal.Ignore(syscall.SIGHUP)
	defer signal.Reset(syscall.SIGHUP)
	if signals := shutdownSignals(); slices.Contains(signals, os.Signal(syscall.SIGHUP)) {
		t.Errorf("signals = %v, want SIGHUP to stay ignored under nohup", signals)
	}
}

// 第二个信号强制退出，但关闭终端时重复送达的 SIGHUP 不算。
func TestWaitForceSignalIgnoresHangup(t *testing.T) {
	signals := make(chan os.Signal, 3)
	got := make(chan os.Signal, 1)
	go func() { got <- waitForceSignal(signals) }()
	signals <- syscall.SIGHUP
	signals <- syscall.SIGHUP
	select {
	case sig := <-got:
		t.Fatalf("%v forced the exit", sig)
	case <-time.After(100 * time.Millisecond):
	}
	signals <- syscall.SIGINT
	select {
	case sig := <-got:
		if sig != syscall.SIGINT {
			t.Errorf("signal = %v", sig)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGINT was ignored")
	}
}
