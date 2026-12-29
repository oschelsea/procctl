//go:build !windows

package main

import (
	"bufio"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"procctl/internal/app"
	"procctl/model"
)

// startForeground 以前台守护模式启动控制器，等编排完成后返回它和受管进程 web 的 PID。
func startForeground(t *testing.T, p *e2eProduct, configure func(*exec.Cmd)) (*exec.Cmd, chan error, int) {
	t.Helper()
	cmd := exec.Command(p.exe, "--daemon")
	cmd.Dir = p.dir
	if configure != nil {
		configure(cmd)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if status := app.ReadControllerStatus(p.dir + "/data"); status != nil && status.ControllerPid == cmd.Process.Pid && status.State == "RUNNING" {
			return cmd, exited, status.Processes[0].PID
		}
	}
	t.Fatal("the controller did not reach RUNNING")
	return nil, nil, 0
}

func waitForeground(t *testing.T, exited chan error) error {
	t.Helper()
	select {
	case err := <-exited:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("the controller did not exit")
		return nil
	}
}

// SIGTERM 触发优雅关闭并以 0 退出；关闭途中再次收到信号则立即强制退出。
func TestE2ESignals(t *testing.T) {
	t.Run("graceful", func(t *testing.T) {
		p := newE2EProduct(t)
		p.write("processes.yml", p.helperConfig("web"))
		cmd, exited, managed := startForeground(t, p, nil)
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		if err := waitForeground(t, exited); err != nil {
			t.Errorf("exit = %v, want 0", err)
		}
		if status := p.status(); status.State != "STOPPED" || model.IsPidAlive(managed) {
			t.Errorf("status = %+v, managed alive = %v", status, model.IsPidAlive(managed))
		}
	})
	t.Run("forced", func(t *testing.T) {
		p := newE2EProduct(t)
		// 忽略 SIGTERM 的进程使优雅关闭持续到 shutdown.timeout。
		p.write("processes.yml", `version: 2
processes:
  - name: web
    exec: {command: /bin/sh, args: [-c, 'trap "" TERM; while :; do sleep 1; done']}
    restart: {policy: never}
    health: {type: disabled}
    shutdown: {timeout: 60s}
`)
		cmd, exited, managed := startForeground(t, p, nil)
		t.Cleanup(func() { _ = syscall.Kill(-managed, syscall.SIGKILL) })
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if err := waitForeground(t, exited); err == nil || cmd.ProcessState.ExitCode() != 1 {
			t.Errorf("exit = %v, want 1", err)
		}
	})
}

// 读取控制器输出的程序先退出（如 procctl --daemon 2>&1 | head）：控制器不能随之被 SIGPIPE 终止，
// 否则受管进程就无人看管了。
func TestE2ESurvivesBrokenPipe(t *testing.T) {
	p := newE2EProduct(t)
	p.write("processes.yml", p.helperConfig("web"))
	cmd, exited, managed := startForeground(t, p, func(cmd *exec.Cmd) {
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, _ = bufio.NewReader(stderr).ReadString('\n')
			_ = stderr.Close()
		}()
	})
	p.expect(0, []string{"ctl", "restart", "web"}) // 产生日志
	select {
	case err := <-exited:
		t.Fatalf("the controller exited: %v", err)
	default:
	}
	if output := p.expect(0, []string{"status"}, "RUNNING"); strings.Contains(output, fmt.Sprintf("pid=%d ", managed)) {
		t.Errorf("web was not restarted:\n%s", output)
	}
	p.expect(0, []string{"stop"}, "已停止")
	if err := waitForeground(t, exited); err != nil {
		t.Errorf("exit of %d = %v", cmd.Process.Pid, err)
	}
}
