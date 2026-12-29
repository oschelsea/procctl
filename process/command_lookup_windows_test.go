//go:build windows

package process

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
)

// 配置里省略扩展名、且只存在于工作目录（不在 PATH 上）的命令，经配置加载后必须能真正启动：
// 可执行文件与批处理各一例，隐藏窗口模式（默认）下由运行器直接创建进程。
func TestBareCommandInWorkingDirectoryStartsThroughConfig(t *testing.T) {
	for _, c := range []struct {
		name, file string
		args       string
	}{
		{"executable", "managed-app.exe", `["-test.run=^TestIOHelperProcess$", "--", "hello world"]`},
		{"batch", "launch.cmd", `["hello world"]`},
	} {
		t.Run(c.name, func(t *testing.T) {
			base, work := t.TempDir(), t.TempDir()
			if filepath.Ext(c.file) == ".exe" {
				work = filepath.Dir(copyHelperExe(t))
			} else {
				writeForwarder(t, filepath.Join(work, c.file))
			}
			report := filepath.Join(work, "report")
			command := c.file[:len(c.file)-len(filepath.Ext(c.file))]
			yaml := "version: 2\nprocesses:\n  - name: web\n    exec:\n      command: " + command +
				"\n      args: " + c.args +
				"\n      workingDirectory: '" + work + "'" +
				"\n      environment:\n        GO_IO_HELPER: dump\n        GO_IO_REPORT: '" + report + "'\n"
			path := filepath.Join(base, "processes.yml")
			requireNoError(t, os.WriteFile(path, []byte(yaml), 0o644))
			cfg, err := config.NewConfigLoader().LoadFromFile(path)
			requireNoError(t, err)
			spec := cfg.Specs[0]
			if want := filepath.Join(work, c.file); spec.Exec.Command != want {
				t.Fatalf("command = %q, want %q", spec.Exec.Command, want)
			}

			handle := startIO(t, spec)
			if !waitLeftoverExit(handle, 30*time.Second) {
				t.Fatal("the program did not exit")
			}
			got := readReport(t, report)
			if len(got.Args) != 1 || got.Args[0] != "hello world" {
				t.Errorf("args = %q, want [hello world]", got.Args)
			}
			if !sameFile(t, got.Dir, work) {
				t.Errorf("working directory = %q, want %q", got.Dir, work)
			}
		})
	}
}

func sameFile(t *testing.T, a, b string) bool {
	t.Helper()
	left, err := os.Stat(a)
	requireNoError(t, err)
	right, err := os.Stat(b)
	requireNoError(t, err)
	return os.SameFile(left, right)
}
