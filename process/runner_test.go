package process

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

// 开启输出重定向但只配置了其中一路文件时，未配置的一路不能经由管道丢弃：
// 实例留下继承了该句柄的子进程后，主进程的退出仍必须能被立即确认，
// 否则 Supervisor 永远收不到退出事件，也就不会重启。
func TestRunnerConfirmsExitWhenChildKeepsUnconfiguredOutput(t *testing.T) {
	spec := supervisorTestSpec(t, "leaked-output", "spawn_inherit_exit")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	spec.Exec.Environment["GO_HELPER_CHILD_PID_FILE"] = pidFile
	spec.Output = config.OutputSpec{Redirect: true, StdoutFile: filepath.Join(dir, "stdout.log")}

	// 子进程持有临时目录中的文件与工作目录，必须先确认它退出，临时目录才能被清理。
	t.Cleanup(func() {
		data, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		childPID, _ := strconv.Atoi(string(data))
		if childPID <= 0 {
			return
		}
		forceKillProcess(childPID)
		for deadline := time.Now().Add(5 * time.Second); model.IsPidAlive(childPID) && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
		}
	})

	handle, err := NewOSProcessRunner().Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-handle.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("主进程已退出，但退出确认被仍持有输出句柄的子进程阻塞")
	}
	if exit := handle.Wait(); exit.Code != 0 {
		t.Fatalf("helper exit = %+v, want code 0", exit)
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("child PID was not reported: %v", err)
	}
	childPID, _ := strconv.Atoi(string(data))
	if childPID <= 0 || !model.IsPidAlive(childPID) {
		t.Fatalf("child process %d should outlive the leader in this scenario", childPID)
	}
}

// 输出文件缺失或无法打开时，对应的一路必须交给 os/exec 绑定空设备（nil），不能建立管道。
func TestConfigureSpecOutputNeverUsesPipes(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		output config.OutputSpec
	}{
		{"两路都未配置", config.OutputSpec{Redirect: true}},
		{"仅配置 stdout", config.OutputSpec{Redirect: true, StdoutFile: filepath.Join(dir, "out.log")}},
		{"仅配置 stderr", config.OutputSpec{Redirect: true, StderrFile: filepath.Join(dir, "err.log")}},
		{"stdout 未配置且合并 stderr", config.OutputSpec{Redirect: true, RedirectErrorToStdout: true}},
		{"输出目录无法创建", config.OutputSpec{Redirect: true, StdoutFile: filepath.Join(blocker, "sub", "out.log")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("placeholder")
			closers := configureSpecOutput(cmd, tc.output, false)
			defer closeClosers(closers)
			for stream, writer := range map[string]any{"stdout": cmd.Stdout, "stderr": cmd.Stderr} {
				if writer == nil {
					continue
				}
				if _, ok := writer.(*os.File); !ok {
					t.Fatalf("%s 使用了 %T：非 *os.File 的 writer 会让 os/exec 建立管道", stream, writer)
				}
			}
		})
	}
}

// failingShellCommand 返回一条能正常运行、但以非零状态结束的命令。
func failingShellCommand() (string, []string) {
	if runtime.GOOS == "windows" {
		return "cmd", []string{"/c", "exit 3"}
	}
	return "sh", []string{"-c", "exit 3"}
}

// shutdown.command 根本无法执行（命令不存在）时关闭请求并没有发出，
// 不应再按 shutdown.timeout 空等实例“自行退出”：这里把超时设得很长，若仍在等待测试会明显超时。
func TestTerminateDoesNotWaitWhenShutdownCommandCannotRun(t *testing.T) {
	spec := supervisorTestSpec(t, "broken-shutdown-command", "sleep")
	spec.Shutdown.Command = filepath.Join(t.TempDir(), "no-such-shutdown-command")
	spec.Shutdown.Timeout = 20 * time.Second
	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killProcessTree(newTreeMember(handle.PID)) })

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	start := time.Now()
	if err := runner.Terminate(ctx, spec, handle); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("Terminate waited %s although the shutdown command could not be started", elapsed)
	}
	if !handleExited(handle) {
		t.Fatal("process survived Terminate")
	}
}

// shutdown.command 以非零状态结束不代表关闭请求没有送达（例如请求发出后服务端立即断开连接），
// 仍须在 shutdown.timeout 内等待实例自行退出，而不是立刻发送终止信号。
func TestTerminateStillWaitsWhenShutdownCommandExitsNonZero(t *testing.T) {
	spec := supervisorTestSpec(t, "failing-shutdown-command", "delay_exit")
	spec.Exec.Environment["GO_HELPER_DELAY"] = "1500ms"
	spec.Exec.Environment["GO_HELPER_EXIT_CODE"] = "7"
	spec.Shutdown.Command, spec.Shutdown.Args = failingShellCommand()
	spec.Shutdown.Timeout = 20 * time.Second
	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killProcessTree(newTreeMember(handle.PID)) })

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := runner.Terminate(ctx, spec, handle); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if exit := handle.Wait(); exit.Code != 7 {
		t.Fatalf("instance was terminated instead of being allowed to exit on its own: %+v", exit)
	}
}

func writeSizedFile(t *testing.T, path, marker string, size int) {
	t.Helper()
	content := marker + strings.Repeat("x", size-len(marker))
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFilePrefix(t *testing.T, path string, length int) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(data) > length {
		data = data[:length]
	}
	return string(data)
}

// 达到上限的输出文件在启动时成为第 1 个归档，已有归档依次后移，超出保留数量的删除。
func TestRotateOutputFileShiftsArchives(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "stdout.log")
	writeSizedFile(t, path, "current", 2048)
	writeSizedFile(t, filepath.Join(dir, "stdout.1.log"), "older-1", 16)
	writeSizedFile(t, filepath.Join(dir, "stdout.2.log"), "older-2", 16)
	// 此前保留数量更大时留下的归档也要清掉。
	writeSizedFile(t, filepath.Join(dir, "stdout.3.log"), "older-3", 16)

	if err := rotateOutputFile(path, 1024, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("active file should have been moved away, stat err = %v", err)
	}
	if got := readFilePrefix(t, filepath.Join(dir, "stdout.1.log"), 7); got != "current" {
		t.Fatalf("stdout.1.log holds %q, want the previous active file", got)
	}
	if got := readFilePrefix(t, filepath.Join(dir, "stdout.2.log"), 7); got != "older-1" {
		t.Fatalf("stdout.2.log holds %q, want the previous first archive", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "stdout.3.log")); !os.IsNotExist(err) {
		t.Fatalf("archive beyond maxBackups should be deleted, stat err = %v", err)
	}
}

func TestRotateOutputFileLeavesSmallOrUnlimitedFilesAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out")
	writeSizedFile(t, path, "current", 512)
	for _, maxSize := range []int64{0, 1024} {
		if err := rotateOutputFile(path, maxSize, 3); err != nil {
			t.Fatal(err)
		}
		if got := readFilePrefix(t, path, 7); got != "current" {
			t.Fatalf("file below the limit (maxSize=%d) was touched", maxSize)
		}
	}
	if err := rotateOutputFile(filepath.Join(dir, "missing.log"), 1, 3); err != nil {
		t.Fatalf("missing file should be ignored: %v", err)
	}
	// 没有扩展名的文件，序号直接追加在末尾。
	if err := rotateOutputFile(path, 256, 3); err != nil {
		t.Fatal(err)
	}
	if got := readFilePrefix(t, filepath.Join(dir, "out.1"), 7); got != "current" {
		t.Fatalf("archive of an extensionless file holds %q", got)
	}
}

// 启动实例时，已达到 output.maxSize 的输出文件先归档，新实例写入新文件。
func TestRunnerArchivesOversizedOutputOnStart(t *testing.T) {
	spec := supervisorTestSpec(t, "output-archive", "sleep")
	dir := t.TempDir()
	stdout := filepath.Join(dir, "stdout.log")
	stderr := filepath.Join(dir, "stderr.log")
	writeSizedFile(t, stdout, "old-out", 4096)
	writeSizedFile(t, stderr, "old-err", 100)
	spec.Output = config.OutputSpec{Redirect: true, StdoutFile: stdout, StderrFile: stderr, MaxSize: 1024, MaxBackups: 3}

	runner := NewOSProcessRunner()
	handle, err := runner.Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		killProcessTree(newTreeMember(handle.PID))
		waitLeftoverExit(handle, 5*time.Second)
	})

	if got := readFilePrefix(t, filepath.Join(dir, "stdout.1.log"), 7); got != "old-out" {
		t.Fatalf("oversized stdout was not archived, stdout.1.log holds %q", got)
	}
	info, err := os.Stat(stdout)
	if err != nil || info.Size() >= 1024 {
		t.Fatalf("new instance should write to a fresh stdout file: info=%v err=%v", info, err)
	}
	// 未达到上限的文件继续追加。
	if _, err := os.Stat(filepath.Join(dir, "stderr.1.log")); !os.IsNotExist(err) {
		t.Fatalf("stderr below the limit must not be archived, stat err = %v", err)
	}
	if got := readFilePrefix(t, stderr, 7); got != "old-err" {
		t.Fatalf("stderr below the limit lost its content: %q", got)
	}
}
