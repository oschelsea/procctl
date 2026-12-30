package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"procctl/model"
)

// topLevelWindow 返回当前桌面上标题为 title 的可见窗口；没有时返回 0。经典控制台与 Windows Terminal 都以它为窗口标题。
func topLevelWindow(title string) uintptr {
	var found uintptr
	var buffer [256]uint16
	user32.NewProc("EnumWindows").Call(syscall.NewCallback(func(window, _ uintptr) uintptr {
		user32.NewProc("GetWindowTextW").Call(window, uintptr(unsafe.Pointer(&buffer[0])), uintptr(len(buffer)))
		visible, _, _ := user32.NewProc("IsWindowVisible").Call(window)
		if visible != 0 && windows.UTF16ToString(buffer[:]) == title {
			found = window
			return 0
		}
		return 1
	}), 0)
	return found
}

// 受管进程的启动方式 × 结束方式。策略是默认的 on-failure：单元格写明之后是“停止”还是“重启”。
//
// 可见控制台会在当前桌面上真的打开窗口，这些行默认跳过，用环境变量 PROCCTL_VISIBLE_TESTS=1 开启。
func TestE2ELaunchMatrix(t *testing.T) {
	buildBinary(t)
	for launch, row := range matrixTable(t, "launch") {
		window, kind, _ := strings.Cut(launch, "，")
		if (window != "隐藏" && window != "可见") || (kind != "程序" && kind != "批处理") {
			t.Errorf("无法识别的行名: %s", launch)
			continue
		}
		for ending, want := range row {
			if want == "不适用" {
				continue
			}
			t.Run(launch+"/"+ending, func(t *testing.T) {
				visible := window == "可见"
				if !visible {
					t.Parallel()
				} else if os.Getenv("PROCCTL_VISIBLE_TESTS") == "" {
					t.Skip("会打开控制台窗口；设置 PROCCTL_VISIBLE_TESTS=1 后执行")
				}
				checkLaunch(t, visible, kind == "批处理", ending, want)
			})
		}
	}
}

func checkLaunch(t *testing.T, visible, batch bool, ending, want string) {
	p := &matrixProduct{e2eProduct: newE2EProduct(t)}
	title := fmt.Sprintf("procctl-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	command := testExecutable(t)
	if batch {
		p.write("run.cmd", "@\"%GO_E2E_EXE%\" %*\r\n")
		command = "run"
	}
	pidFile := filepath.Join(p.dir, "real.pid")
	p.write("processes.yml", fmt.Sprintf(`version: 2
processes:
  - name: web
    displayName: %s
    exec: {command: '%s', args: ['-test.run=^TestE2EHelperProcess$'], visibleConsole: %v, environment: {GO_E2E_HELPER: '1', GO_E2E_EXE: '%s', GO_E2E_PIDFILE: '%s'}}
    restart: {policy: on-failure, initialDelay: 1s, jitter: 0}
    health: {type: disabled}
    shutdown: {timeout: 1s}
`, title, command, visible, testExecutable(t), pidFile))
	// opened 等到出现新的真实进程（以及它的窗口）。终端刚创建时还没有准备好，此时结束进程会在终端里留下报错。
	opened := func(previous int) (pid int, window uintptr) {
		t.Helper()
		p.eventually("the real process and its window", func() bool {
			if pids := reportedPIDs(pidFile); len(pids) > 0 {
				pid = pids[len(pids)-1]
			}
			if visible {
				window = topLevelWindow(title)
			}
			return pid > 0 && pid != previous && (window != 0) == visible
		})
		if visible {
			time.Sleep(time.Second)
		}
		return pid, window
	}
	p.expect(0, []string{"start"})
	first, window := opened(0)
	p.controller, p.managed = p.currentPIDs()
	if direct := !visible && !batch; (p.managed == first) != direct {
		t.Errorf("managed pid = %d, real pid = %d", p.managed, first)
	}
	exit := func(code int) {
		if err := os.WriteFile(pidFile+e2eExitSuffix, fmt.Append(nil, first, code), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stopped := false // 由命令停止，而不是自己结束
	switch ending {
	case "ctl stop":
		stopped = true
		p.expect(0, []string{"ctl", "stop", "web"})
	case "stop":
		stopped = true
		p.expect(0, []string{"stop"})
	case "控制器崩溃后 stop":
		stopped = true
		killAndWait(t, p.controller)
		p.expect(0, []string{"stop"})
	case "程序返回 0":
		exit(0)
	case "程序返回 3":
		exit(3)
	case "真实进程被结束":
		killAndWait(t, first)
	case "外层 cmd 被结束":
		killAndWait(t, p.managed)
	case "关闭窗口":
		const wmClose = 0x0010
		user32.NewProc("PostMessageW").Call(window, wmClose, 0, 0)
	default:
		t.Fatalf("无法识别的结束方式: %s", ending)
	}
	switch want {
	case "重启":
		second, _ := opened(first)
		if !model.IsPidAlive(second) {
			t.Error("the new instance is not running")
		}
		p.expect(0, []string{"stop"})
		if model.IsPidAlive(second) {
			t.Error("the new instance survived stop")
		}
	case "停止":
		if !stopped {
			p.eventually("web to be STOPPED", func() bool {
				_, output := p.run("", "ctl", "status", "web")
				return strings.Contains(output, "STOPPED")
			})
			p.expect(0, []string{"stop"})
		}
		if pids := reportedPIDs(pidFile); len(pids) != 1 {
			t.Errorf("instances = %v, want only one", pids)
		}
	default:
		t.Fatalf("无法识别的结果: %s", want)
	}
	if model.IsPidAlive(first) {
		t.Error("the first instance is still running")
	}
	if visible {
		p.eventually("the window to disappear", func() bool { return topLevelWindow(title) == 0 })
	}
}
