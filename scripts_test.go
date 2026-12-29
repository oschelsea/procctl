package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// scripts/ 下的启停脚本由用户复制到产品根目录使用。这里用测试程序自身充当 procctl，
// 只检查脚本的职责：在产品目录中、以正确的操作和参数调用它，并如实传回退出码。

type scriptCall struct {
	Args []string
	Dir  string
	Exe  string
}

// runScriptStub 在 GO_SCRIPT_STUB 给出的文件中记录自己被如何调用，并以 GO_SCRIPT_EXIT 退出（见 TestMain）。
func runScriptStub() {
	dir, _ := os.Getwd()
	exe, _ := os.Executable()
	data, _ := json.Marshal(scriptCall{Args: os.Args[1:], Dir: dir, Exe: exe})
	_ = os.WriteFile(os.Getenv("GO_SCRIPT_STUB"), data, 0o644)
	code, _ := strconv.Atoi(os.Getenv("GO_SCRIPT_EXIT"))
	os.Exit(code)
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestProductScripts(t *testing.T) {
	extension, program := ".sh", "procctl"
	if runtime.GOOS == "windows" {
		extension, program = ".bat", "procctl.exe"
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	onPath, elsewhere := t.TempDir(), t.TempDir()
	copyFile(t, self, filepath.Join(onPath, program))
	systemPath := os.Getenv("PATH")

	// run 返回脚本的退出码、标准输出、标准错误，以及 procctl 被调用的情况（没有调用时为 nil）。
	run := func(t *testing.T, script, path string, args ...string) (int, string, string, *scriptCall) {
		t.Helper()
		record := filepath.Join(t.TempDir(), "call.json")
		var stdout, stderr strings.Builder
		cmd := exec.Command(script, args...)
		if runtime.GOOS == "windows" {
			// 与任务计划、CI 等相同：以 cmd /c 的退出码判断成败。
			// 脚本路径和参数都带引号时 cmd /c 会剥错引号，此时前面要加 call。
			prefix := []string{"/d", "/c", script}
			if len(args) > 0 {
				prefix = []string{"/d", "/c", "call", script}
			}
			cmd = exec.Command("cmd", append(prefix, args...)...)
		}
		cmd.Dir, cmd.Stdout, cmd.Stderr = elsewhere, &stdout, &stderr
		cmd.Env = append(os.Environ(), "GO_SCRIPT_STUB="+record, "GO_SCRIPT_EXIT=3", "PATH="+path)
		var exitErr *exec.ExitError
		if err := cmd.Run(); err != nil && !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		var call *scriptCall
		if data, err := os.ReadFile(record); err == nil {
			call = &scriptCall{}
			if err := json.Unmarshal(data, call); err != nil {
				t.Fatal(err)
			}
		}
		return cmd.ProcessState.ExitCode(), stdout.String(), stderr.String(), call
	}
	sameFile := func(a, b string) bool {
		first, errA := os.Stat(a)
		second, errB := os.Stat(b)
		return errA == nil && errB == nil && os.SameFile(first, second)
	}

	for _, operation := range []string{"start", "stop", "status", "restart"} {
		t.Run(operation, func(t *testing.T) {
			product := filepath.Join(t.TempDir(), "产品 目录")
			if err := os.Mkdir(product, 0o755); err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(product, operation+extension)
			copyFile(t, filepath.Join("scripts", operation+extension), script)

			code, stdout, stderr, call := run(t, script, systemPath)
			if code != 1 || call != nil || !strings.Contains(stderr, "未找到 procctl") || stdout != "" {
				t.Errorf("without procctl: exit %d, call %+v, stdout %q, stderr %q", code, call, stdout, stderr)
			}

			withProgram := onPath + string(os.PathListSeparator) + systemPath
			if code, _, stderr, call = run(t, script, withProgram); code != 3 || call == nil || !sameFile(call.Dir, product) ||
				!slices.Equal(call.Args, []string{operation}) || !sameFile(call.Exe, filepath.Join(onPath, program)) {
				t.Errorf("procctl on PATH: exit %d, call %+v, stderr %q", code, call, stderr)
			}

			// 产品目录中的优先于 PATH 中的；参数原样传递。
			copyFile(t, self, filepath.Join(product, program))
			if code, _, stderr, call = run(t, script, withProgram, "my config.yml", "--force"); code != 3 || call == nil || !sameFile(call.Dir, product) ||
				!slices.Equal(call.Args, []string{operation, "my config.yml", "--force"}) || !sameFile(call.Exe, filepath.Join(product, program)) {
				t.Errorf("procctl in the product directory: exit %d, call %+v, stderr %q", code, call, stderr)
			}
		})
	}
}
