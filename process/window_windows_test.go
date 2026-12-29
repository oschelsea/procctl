package process

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"procctl/config"
)

// 本文件验证 Windows 上的优雅停止：对有窗口的程序先请求关闭，给它保存数据的时间，不肯关闭才强制终止。

// TestWindowHelperProcess 不是测试，而是带一个隐藏窗口的辅助进程。收到关闭请求后，GO_WINDOW_ON_CLOSE 为时长时
// 过这么久写下标记文件并退出，为 "ignore" 时不予理会。
func TestWindowHelperProcess(t *testing.T) {
	onClose := os.Getenv("GO_WINDOW_ON_CLOSE")
	if onClose == "" {
		return
	}
	const (
		wmClose            = 0x0010
		wsOverlappedWindow = 0x00CF0000
		pmRemove           = 1
	)
	gwlpWndProc := -4
	runtime.LockOSThread() // 窗口消息只送到创建它的线程
	user32 := syscall.NewLazyDLL("user32.dll")
	class, _ := syscall.UTF16PtrFromString("STATIC")
	title, _ := syscall.UTF16PtrFromString("procctl test")
	window, _, err := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(class)), uintptr(unsafe.Pointer(title)),
		wsOverlappedWindow, 0, 0, 100, 100, 0, 0, 0, 0)
	if window == 0 {
		_ = os.WriteFile(os.Getenv("GO_WINDOW_READY"), []byte("CreateWindowEx: "+err.Error()), 0o644)
		os.Exit(3)
	}
	requested := false
	defWindowProc := user32.NewProc("DefWindowProcW")
	user32.NewProc("SetWindowLongPtrW").Call(window, uintptr(gwlpWndProc), syscall.NewCallback(func(hwnd, message, w, l uintptr) uintptr {
		if message == wmClose {
			requested = true
			return 0
		}
		result, _, _ := defWindowProc.Call(hwnd, message, w, l)
		return result
	}))
	_ = os.WriteFile(os.Getenv("GO_WINDOW_READY"), []byte("ready"), 0o644)
	var message [64]byte // 大于 MSG 结构
	peek, dispatch := user32.NewProc("PeekMessageW"), user32.NewProc("DispatchMessageW")
	delay, delayErr := time.ParseDuration(onClose)
	for deadline := time.Now().Add(5 * time.Minute); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		for {
			if got, _, _ := peek.Call(uintptr(unsafe.Pointer(&message[0])), 0, 0, 0, pmRemove); got == 0 {
				break
			}
			dispatch.Call(uintptr(unsafe.Pointer(&message[0])))
		}
		if requested && delayErr == nil {
			time.Sleep(delay)
			_ = os.WriteFile(os.Getenv("GO_WINDOW_MARKER"), []byte("saved"), 0o644)
			os.Exit(0)
		}
	}
	os.Exit(4)
}

// windowExe 返回以窗口程序（而非控制台程序）运行的测试二进制副本：只有 PE 头中的子系统字段不同。
// 控制台程序会附带一个 conhost 子进程，它收不到关闭请求，整棵树都会被直接强制终止。
func windowExe(t *testing.T) string {
	t.Helper()
	image, err := os.ReadFile(helperExe(t))
	requireNoError(t, err)
	const consoleSubsystem, windowSubsystem = 3, 2
	subsystem := image[int(binary.LittleEndian.Uint32(image[0x3c:]))+4+20+68:]
	if got := binary.LittleEndian.Uint16(subsystem); got != consoleSubsystem {
		t.Fatalf("unexpected PE subsystem %d", got)
	}
	binary.LittleEndian.PutUint16(subsystem, windowSubsystem)
	path := filepath.Join(t.TempDir(), "window.exe")
	requireNoError(t, os.WriteFile(path, image, 0o755))
	return path
}

// windowSpec 返回窗口程序的配置及其退出前写下的标记文件；ready 等到窗口已经创建。
func windowSpec(t *testing.T, onClose string) (spec config.ProcessSpec, marker string, ready func()) {
	t.Helper()
	dir := t.TempDir()
	marker, readyFile := filepath.Join(dir, "saved"), filepath.Join(dir, "ready")
	spec = fakeSpec("window")
	spec.Exec = config.ExecSpec{
		Command: windowExe(t), Args: []string{"-test.run=^TestWindowHelperProcess$"}, WorkingDir: dir,
		Environment: map[string]string{"GO_WINDOW_ON_CLOSE": onClose, "GO_WINDOW_READY": readyFile, "GO_WINDOW_MARKER": marker},
	}
	return spec, marker, func() {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if data, err := os.ReadFile(readyFile); err == nil && len(data) > 0 {
				if string(data) != "ready" {
					t.Skipf("当前会话无法创建窗口: %s", data)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the window was not created")
			}
		}
	}
}

func requireSaved(t *testing.T, marker string, want bool) {
	t.Helper()
	if _, err := os.Stat(marker); (err == nil) != want {
		t.Errorf("marker written on a graceful exit: %v, want %v", err == nil, want)
	}
}

func TestStopAsksWindowToClose(t *testing.T) {
	spec, marker, ready := windowSpec(t, "700ms")
	spec.Shutdown.Timeout = 30 * time.Second
	s := NewProcessSupervisor(spec, nil, nil, nil)
	t.Cleanup(func() { _ = s.Close(testCtx(t, 20*time.Second)) })
	ctx := testCtx(t, 60*time.Second)
	requireNoError(t, s.Start(ctx))
	ready()
	begin := time.Now()
	requireNoError(t, s.Stop(ctx))
	if elapsed := time.Since(begin); elapsed < 700*time.Millisecond || elapsed > 15*time.Second {
		t.Errorf("stop took %s, want it to end soon after the window closes", elapsed)
	}
	requireSaved(t, marker, true)
	if got := s.Snapshot(); got.Phase != PhaseStopped || got.LastExit == nil || got.LastExit.Code != 0 || !got.LastExit.Expected {
		t.Errorf("state = %+v, last exit = %+v", got, got.LastExit)
	}
}

func TestStopForcesWindowThatRefusesToClose(t *testing.T) {
	spec, marker, ready := windowSpec(t, "ignore")
	spec.Shutdown.Timeout = time.Second
	s := NewProcessSupervisor(spec, nil, nil, nil)
	t.Cleanup(func() { _ = s.Close(testCtx(t, 20*time.Second)) })
	ctx := testCtx(t, 60*time.Second)
	requireNoError(t, s.Start(ctx))
	ready()
	begin := time.Now()
	requireNoError(t, s.Stop(ctx))
	if elapsed := time.Since(begin); elapsed < spec.Shutdown.Timeout || elapsed > 15*time.Second {
		t.Errorf("stop took %s, want about shutdown.timeout (%s)", elapsed, spec.Shutdown.Timeout)
	}
	requireSaved(t, marker, false)
}

// 遗留进程清理同样先请求关闭：登记过的按进程树处理，按关键字找到的只处理它自己。
func TestCleanupAsksWindowToClose(t *testing.T) {
	for _, source := range []string{sourceRegistry, sourceKeyword} {
		t.Run(source, func(t *testing.T) {
			spec, marker, ready := windowSpec(t, "300ms")
			spec.Shutdown.Timeout = 30 * time.Second
			handle := startIO(t, spec)
			ready()
			registry := emptyRegistry(t)
			if source == sourceRegistry {
				registry.RecordProcess(spec.Name, handle.PID, 1, launchFingerprint(spec))
			} else {
				spec.Cleanup.CommandLineKeywords = []string{spec.Exec.Command}
			}
			begin := time.Now()
			NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
			if elapsed := time.Since(begin); elapsed > 15*time.Second {
				t.Errorf("cleanup took %s", elapsed)
			}
			if !waitLeftoverExit(handle, time.Second) {
				t.Fatal("the leftover process is still running")
			}
			requireSaved(t, marker, true)
		})
	}
}
