package process

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"procctl/config"
)

func runToExit(t *testing.T, spec config.ProcessSpec) ProcessExit {
	t.Helper()
	handle := startIO(t, spec)
	if !waitLeftoverExit(handle, 15*time.Second) {
		t.Fatal("helper did not exit")
	}
	return handle.Wait()
}

func fileText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func TestRunnerRejectsUnstartableCommands(t *testing.T) {
	for name, command := range map[string]string{
		"empty": "", "blank": "  ", "missing": filepath.Join(t.TempDir(), "no-such-program"), "not on PATH": "procctl-no-such-program",
	} {
		spec := fakeSpec("bad")
		spec.Exec.Command = command
		if handle, err := NewOSProcessRunner().Start(spec, 1); err == nil {
			forceKillProcess(handle.PID)
			t.Errorf("%s command was started", name)
		}
	}
	spec, _ := ioSpec(t, "dump")
	spec.Exec.WorkingDir = filepath.Join(t.TempDir(), "missing")
	if handle, err := NewOSProcessRunner().Start(spec, 1); err == nil {
		forceKillProcess(handle.PID)
		t.Error("missing working directory was accepted")
	}
}

// 参数原样到达目标进程，环境变量在继承的基础上覆盖，工作目录与退出码如实传递。
func TestRunnerPassesLaunchContext(t *testing.T) {
	t.Setenv("GO_IO_VALUE", "inherited")
	args := []string{"plain", "with space", `quote"inside`, `trailing\`, `C:\my data\`, "", "中文 参数", "%PATH%", "a&b|c>d", "$HOME", "*"}
	for _, override := range []string{"", "覆盖 value=1"} {
		spec, report := ioSpec(t, "dump", args...)
		spec.Exec.Environment["GO_IO_EXIT"] = "7"
		want := "inherited"
		if override != "" {
			spec.Exec.Environment["GO_IO_VALUE"] = override
			want = override
		}
		if exit := runToExit(t, spec); exit.Code != 7 || exit.Err == nil {
			t.Fatalf("exit = %+v, want code 7", exit)
		}
		var got ioReport
		if err := json.Unmarshal([]byte(fileText(t, report)), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Args, args) {
			t.Errorf("args = %q\nwant  %q", got.Args, args)
		}
		if got.Value != want || got.Path == "" {
			t.Errorf("environment: value %q (want %q), PATH empty: %v", got.Value, want, got.Path == "")
		}
		if canonicalExecutablePath(got.Dir) != canonicalExecutablePath(spec.Exec.WorkingDir) {
			t.Errorf("working dir = %q, want %q", got.Dir, spec.Exec.WorkingDir)
		}
	}
}

func TestRunnerOutputRedirection(t *testing.T) {
	cases := []struct {
		name           string
		output         func(dir string) config.OutputSpec
		stdout, stderr string
	}{
		{"separate files", func(dir string) config.OutputSpec {
			return config.OutputSpec{Redirect: true, StdoutFile: filepath.Join(dir, "logs", "a", "out.log"), StderrFile: filepath.Join(dir, "logs", "b", "err.log")}
		}, "stdout line\n", "stderr line\n"},
		{"merged", func(dir string) config.OutputSpec {
			return config.OutputSpec{Redirect: true, RedirectErrorToStdout: true, StdoutFile: filepath.Join(dir, "out.log"), StderrFile: filepath.Join(dir, "err.log")}
		}, "stdout line\nstderr line\n", ""},
		{"stderr only", func(dir string) config.OutputSpec {
			return config.OutputSpec{Redirect: true, StderrFile: filepath.Join(dir, "err.log")}
		}, "", "stderr line\n"},
		{"disabled", func(dir string) config.OutputSpec {
			return config.OutputSpec{StdoutFile: filepath.Join(dir, "out.log"), StderrFile: filepath.Join(dir, "err.log")}
		}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, _ := ioSpec(t, "dump")
			spec.Output = tc.output(t.TempDir())
			// 运行两次：后一次启动追加到原文件，不覆盖上一次的输出。
			for run := 1; run <= 2; run++ {
				if exit := runToExit(t, spec); exit.Code != 0 {
					t.Fatalf("exit = %+v", exit)
				}
				for path, want := range map[string]string{spec.Output.StdoutFile: tc.stdout, spec.Output.StderrFile: tc.stderr} {
					if path == "" {
						continue
					}
					if want == "" {
						if _, err := os.Stat(path); !os.IsNotExist(err) {
							t.Errorf("run %d: %s should not exist (%v)", run, filepath.Base(path), err)
						}
						continue
					}
					if got := fileText(t, path); got != strings.Repeat(want, run) {
						t.Errorf("run %d: %s = %q, want %q", run, filepath.Base(path), got, strings.Repeat(want, run))
					}
				}
			}
		})
	}
}

// 输出文件不可用只丢失输出，不能妨碍业务进程启动；可用的那一路照常写入。
func TestRunnerStartsWhenOutputFileIsUnavailable(t *testing.T) {
	spec, _ := ioSpec(t, "dump")
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, nil, 0644); err != nil {
		t.Fatal(err)
	}
	stderr := filepath.Join(dir, "err.log")
	for _, stdout := range []string{filepath.Join(blocker, "sub", "out.log"), dir} {
		_ = os.Remove(stderr)
		spec.Output = config.OutputSpec{Redirect: true, StdoutFile: stdout, StderrFile: stderr}
		if exit := runToExit(t, spec); exit.Code != 0 {
			t.Fatalf("exit = %+v", exit)
		}
		if got := fileText(t, stderr); got != "stderr line\n" {
			t.Errorf("stderr = %q", got)
		}
	}
}

// 归档做不到（归档位置被目录占用）时继续追加原文件，不丢输出也不妨碍启动。
func TestRunnerAppendsWhenArchivingFails(t *testing.T) {
	spec, _ := ioSpec(t, "dump")
	dir := t.TempDir()
	path := filepath.Join(dir, "out.log")
	writeSizedFile(t, path, "old", 64)
	if err := os.MkdirAll(filepath.Join(outputArchiveName(path, 1), "occupied"), 0755); err != nil {
		t.Fatal(err)
	}
	spec.Output = config.OutputSpec{Redirect: true, StdoutFile: path, MaxSize: 10, MaxBackups: 1}
	if exit := runToExit(t, spec); exit.Code != 0 {
		t.Fatalf("exit = %+v", exit)
	}
	if got := fileText(t, path); !strings.HasPrefix(got, "old") || !strings.HasSuffix(got, "stdout line\n") {
		t.Fatalf("output = %q", got)
	}
}

func TestOutputArchiveName(t *testing.T) {
	for input, want := range map[string]string{
		"stdout.log": "stdout.2.log", "app.out.log": "app.out.2.log", "stdout": "stdout.2", filepath.Join("a.b", "out"): filepath.Join("a.b", "out.2"),
	} {
		if got := outputArchiveName(input, 2); got != want {
			t.Errorf("outputArchiveName(%q) = %q, want %q", input, got, want)
		}
	}
}

// 只有"命令根本没能运行"才算没有送达关闭请求；非零退出与超时都视为可能已送达。
func TestRunShutdownCommandReportsDelivery(t *testing.T) {
	spec, report := ioSpec(t, "dump")
	spec.Shutdown.Command, spec.Shutdown.Args = spec.Exec.Command, append(spec.Exec.Args, "bye")
	if !runShutdownCommand(testCtx(t, 15*time.Second), spec) {
		t.Error("successful command reported as not delivered")
	}
	// shutdown.command 与受管进程使用相同的工作目录和环境变量。
	if got := fileText(t, report); !strings.Contains(got, `"bye"`) {
		t.Errorf("shutdown command did not get its arguments: %s", got)
	}
	spec.Exec.Environment["GO_IO_EXIT"] = "4"
	if !runShutdownCommand(testCtx(t, 15*time.Second), spec) {
		t.Error("non-zero exit reported as not delivered")
	}
	spec.Shutdown.Command = filepath.Join(t.TempDir(), "missing")
	if runShutdownCommand(testCtx(t, 15*time.Second), spec) {
		t.Error("missing command reported as delivered")
	}
	hanging, _ := ioSpec(t, "listen")
	hanging.Shutdown.Command, hanging.Shutdown.Args = hanging.Exec.Command, hanging.Exec.Args
	begin := time.Now()
	if !runShutdownCommand(testCtx(t, 300*time.Millisecond), hanging) {
		t.Error("timed out command reported as not delivered")
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Errorf("hanging shutdown command blocked for %s", elapsed)
	}
}

func TestTerminateOfAbsentInstanceIsANoOp(t *testing.T) {
	runner := NewOSProcessRunner()
	spec, _ := ioSpec(t, "dump")
	spec.Shutdown.Command = filepath.Join(t.TempDir(), "must-not-run")
	exited := startIO(t, spec)
	if !waitLeftoverExit(exited, 15*time.Second) {
		t.Fatal("helper did not exit")
	}
	for name, handle := range map[string]*ProcessHandle{"nil": nil, "no pid": {}, "exited": exited} {
		if err := runner.Terminate(context.Background(), spec, handle); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestIsBatchCommand(t *testing.T) {
	for command, want := range map[string]bool{"run.cmd": true, `C:\x\RUN.BAT `: true, "run.exe": false, "bat": false, "": false} {
		if got := isBatchCommand(command); got != want {
			t.Errorf("isBatchCommand(%q) = %v", command, got)
		}
	}
}
