package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"procctl/internal/app"
	"procctl/model"
)

const (
	consoleCtrlC     = "ctrl-c"
	consoleCtrlBreak = "ctrl-break"
	consoleClose     = "close"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	user32   = syscall.NewLazyDLL("user32.dll")
)

// TestE2EConsoleEventHelper 不是测试：附着到目标进程的控制台，再向它发出控制事件，相当于用户在那个窗口里按键或点关闭。
func TestE2EConsoleEventHelper(t *testing.T) {
	event := os.Getenv("GO_E2E_CONSOLE_EVENT")
	if event == "" {
		return
	}
	require := func(step string, ok uintptr, err error) {
		if ok == 0 {
			fmt.Printf("%s: %v\n", step, err)
			os.Exit(3)
		}
	}
	pid, _ := strconv.Atoi(os.Getenv("GO_E2E_CONSOLE_PID"))
	kernel32.NewProc("FreeConsole").Call()
	ok, _, err := kernel32.NewProc("AttachConsole").Call(uintptr(pid))
	require("AttachConsole", ok, err)
	if event == consoleClose {
		const wmClose = 0x0010
		window, _, _ := kernel32.NewProc("GetConsoleWindow").Call()
		kernel32.NewProc("FreeConsole").Call() // 控制台关闭时会终止附着在上面的所有进程
		ok, _, err = user32.NewProc("PostMessageW").Call(window, wmClose, 0, 0)
		require("PostMessage", ok, err)
		os.Exit(0)
	}
	// 自己也附着在这个控制台上，同样会收到事件。
	kernel32.NewProc("SetConsoleCtrlHandler").Call(syscall.NewCallback(func(uint32) uintptr { return 1 }), 1)
	ok, _, err = kernel32.NewProc("GenerateConsoleCtrlEvent").Call(map[string]uintptr{consoleCtrlC: 0, consoleCtrlBreak: 1}[event], 0)
	require("GenerateConsoleCtrlEvent", ok, err)
	time.Sleep(200 * time.Millisecond)
	os.Exit(0)
}

func sendConsoleEvent(t *testing.T, pid int, event string) {
	t.Helper()
	cmd := exec.Command(testExecutable(t), "-test.run=^TestE2EConsoleEventHelper$")
	cmd.Env = append(os.Environ(), "GO_E2E_CONSOLE_EVENT="+event, "GO_E2E_CONSOLE_PID="+strconv.Itoa(pid))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", event, err, output)
	}
}

// 控制台事件 × 前台运行模式。隐藏的控制台窗口同样会收到这些事件。
func TestE2EConsoleEvents(t *testing.T) {
	buildBinary(t)
	// “忽略 Ctrl+C”会由父进程继承：从某些终端或任务启动测试时它是打开的，控制器就收不到 Ctrl+C。
	kernel32.NewProc("SetConsoleCtrlHandler").Call(0, 0)

	launch := func(t *testing.T, mode string, config func(*matrixProduct) string) (*matrixProduct, *exec.Cmd, chan error) {
		p := &matrixProduct{e2eProduct: newE2EProduct(t)}
		p.write("processes.yml", config(p))
		cmd := p.command(strings.Fields(mode)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_CONSOLE}
		input, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan error, 1)
		go func() { exited <- cmd.Wait() }()
		t.Cleanup(func() { _ = input.Close(); _ = cmd.Process.Kill() })
		p.await("RUNNING")
		return p, cmd, exited
	}
	wait := func(t *testing.T, exited chan error) {
		t.Helper()
		select {
		case <-exited:
		case <-time.After(40 * time.Second):
			t.Fatal("the controller did not exit")
		}
	}

	for _, mode := range []string{"", "--daemon"} {
		name := map[string]string{"": "交互", "--daemon": "前台守护"}[mode]
		for _, event := range []string{consoleCtrlC, consoleCtrlBreak, consoleClose} {
			t.Run(name+"/"+event, func(t *testing.T) {
				t.Parallel()
				p, cmd, exited := launch(t, mode, func(p *matrixProduct) string { return p.matrixConfig("", "", matrixPlain) })
				sendConsoleEvent(t, cmd.Process.Pid, event)
				wait(t, exited)
				if code := cmd.ProcessState.ExitCode(); code != 0 {
					t.Errorf("exit code = %d, want 0", code)
				}
				if state := p.status().State; state != "STOPPED" || model.IsPidAlive(p.managed) {
					t.Errorf("state = %s, managed alive = %v", state, model.IsPidAlive(p.managed))
				}
			})
		}

		// 优雅关闭途中再次按键：立即退出，留下的进程由下一条命令收拾。
		t.Run(name+"/ctrl-c twice", func(t *testing.T) {
			t.Parallel()
			p, cmd, exited := launch(t, mode, func(p *matrixProduct) string { return p.hangingShutdown(20 * time.Second) })
			sendConsoleEvent(t, cmd.Process.Pid, consoleCtrlC)
			p.awaitShutdownCommand()
			sendConsoleEvent(t, cmd.Process.Pid, consoleCtrlC)
			wait(t, exited)
			if code := cmd.ProcessState.ExitCode(); code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			if !model.IsPidAlive(p.managed) || !model.IsPidAlive(p.shutdownCommand) {
				t.Error("the forced exit was expected to leave the processes behind")
			}
			p.write("processes.yml", p.matrixConfig("", "", matrixPlain)) // 清理按当前配置进行，不必再等 20 秒
			p.expect(0, []string{"stop"}, "控制器未运行")
			if model.IsPidAlive(p.managed) || model.IsPidAlive(p.shutdownCommand) {
				t.Errorf("after stop: managed alive = %v, shutdown.command alive = %v", model.IsPidAlive(p.managed), model.IsPidAlive(p.shutdownCommand))
			}
		})

		// 关闭窗口只给几秒：优雅关闭来不及做完时系统直接结束控制器，下次启动负责收拾。
		t.Run(name+"/close during a long shutdown", func(t *testing.T) {
			t.Parallel()
			p, cmd, exited := launch(t, mode, func(p *matrixProduct) string { return p.hangingShutdown(30 * time.Second) })
			begin := time.Now()
			sendConsoleEvent(t, cmd.Process.Pid, consoleClose)
			p.awaitShutdownCommand()
			wait(t, exited)
			if elapsed, code := time.Since(begin), cmd.ProcessState.ExitCode(); elapsed > 20*time.Second || code == 0 {
				t.Errorf("exit code = %d after %s", code, elapsed)
			}
			p.write("processes.yml", p.matrixConfig("", "", matrixPlain))
			p.expect(0, []string{"start"})
			if model.IsPidAlive(p.managed) || model.IsPidAlive(p.shutdownCommand) {
				t.Errorf("after start: managed alive = %v, shutdown.command alive = %v", model.IsPidAlive(p.managed), model.IsPidAlive(p.shutdownCommand))
			}
			p.expect(0, []string{"stop"})
		})
	}
}

// otherUserToken 返回当前令牌的受限副本：当前用户与管理员组的 SID 只能用于拒绝，不能用于授权，
// 访问其他进程、管道和文件时得到的结果与另一个普通用户相同。
//
// 它不能代表“另一个用户自己启动控制器”：控制器的管道只授权给所有者，而这里的所有者正是被禁用的那个 SID。
func otherUserToken(t *testing.T) syscall.Token {
	t.Helper()
	var token windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ALL_ACCESS, &token); err != nil {
		t.Fatal(err)
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	disabled := []windows.SIDAndAttributes{{Sid: user.User.Sid}, {Sid: admins}}
	var restricted windows.Token
	const disableMaxPrivilege = 1
	ok, _, err := syscall.NewLazyDLL("advapi32.dll").NewProc("CreateRestrictedToken").Call(uintptr(token), disableMaxPrivilege,
		uintptr(len(disabled)), uintptr(unsafe.Pointer(&disabled[0])), 0, 0, 0, 0, uintptr(unsafe.Pointer(&restricted)))
	if ok == 0 {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restricted.Close() })
	return syscall.Token(restricted)
}

// grantOtherUsers 让其他用户可以使用 dir。
func grantOtherUsers(t *testing.T, dir, rights string) {
	t.Helper()
	if output, err := exec.Command("icacls", dir, "/grant", "*S-1-5-11:(OI)(CI)"+rights).CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v\n%s", err, output)
	}
}

// 外部命令 × 控制器状态，由另一个普通用户执行。行名形如“后台，目录可写”。
func TestE2ECommandMatrixAsAnotherUser(t *testing.T) {
	grantOtherUsers(t, filepath.Dir(buildBinary(t)), "RX")
	for name, row := range matrixTable(t, "other-user") {
		state, access, _ := strings.Cut(name, "，")
		prepare, rights := matrixStates[state], map[string]string{"目录可写": "M", "目录只读": "RX"}[access]
		if prepare == nil || rights == "" {
			t.Errorf("无法识别的行名: %s", name)
			continue
		}
		for column, want := range row {
			t.Run(name+"/"+column, func(t *testing.T) {
				if want == "未验证" {
					t.Skip("受限令牌无法代表另一个用户自己启动的控制器")
				}
				t.Parallel()
				token := otherUserToken(t)
				p := &matrixProduct{e2eProduct: newE2EProduct(t)}
				grantOtherUsers(t, p.dir, rights)
				prepare(p)
				cmd := p.command(matrixArguments(column)...)
				cmd.SysProcAttr = &syscall.SysProcAttr{Token: token, HideWindow: true}
				p.check(cmd, want)
				// 对方清理不了的遗留进程必须仍有登记，有权限的用户之后还能清理它。
				if state == "崩溃后" {
					p.expect(0, []string{"stop"})
					if model.IsPidAlive(p.managed) {
						t.Error("the rightful user can no longer clean up the leftover process")
					}
				}
			})
		}
	}
}

// 没有提升权限时安装、卸载服务，或直接运行服务入口：说明原因，不改动任何东西。
func TestE2EServiceCommandsWithoutElevation(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("当前权限足以登记服务，不在这里真的登记")
	}
	p := newE2EProduct(t)
	p.write("processes.yml", p.helperConfig("web"))
	p.expect(1, []string{"install"}, "Windows 服务管理器", "以管理员身份运行")
	p.expect(1, []string{"uninstall"}, "Windows 服务管理器", "以管理员身份运行")
	p.expect(1, []string{"--service", "--workdir", p.dir})
	if status := app.ReadControllerStatus(filepath.Join(p.dir, "data")); status != nil && status.State != "STOPPED" {
		t.Errorf("a controller was left running: %+v", status)
	}
}
