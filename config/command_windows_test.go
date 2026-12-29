//go:build windows

package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// Windows 上命令可以省略扩展名（app 指 app.exe，run 指 run.cmd）。os/exec 只在 PATH 中查找不带路径的命令名，
// 不看受管进程的工作目录，因此工作目录中的程序要在加载配置时按 PATHEXT 补全为完整路径，否则根本启动不了。
func TestCommandWithoutExtensionResolvesInWorkingDirectory(t *testing.T) {
	t.Setenv("PATHEXT", ".COM;.EXE;.BAT;.CMD")
	base := t.TempDir()
	server := touch(t, base, "server.exe")
	run := touch(t, base, "run.cmd")
	touch(t, base, "gradlew") // 随产品发布的 Unix 脚本，Windows 上不能执行
	gradlew := touch(t, base, "gradlew.bat")
	plain := touch(t, base, "plain")
	tool := touch(t, base, "bin", "tool.bat")
	touch(t, base, "docs", "readme.txt")

	for command, want := range map[string]string{
		"server":      server,
		"SERVER":      server,
		"server.exe":  server,
		"run":         run,
		"gradlew":     gradlew,
		"plain":       plain, // 没有可补全的扩展名：与以前一样指向这个文件
		"bin/tool":    tool,
		`bin\tool`:    tool,
		`.\run`:       run,
		"docs":        "docs",   // 目录不是命令，留给 PATH
		"absent":      "absent", // 工作目录中没有，留给 PATH
		"absent.exe":  "absent.exe",
		`bin\missing`: `bin\missing`,
	} {
		spec := mustLoadProcess(t, base, "    exec:\n      command: '"+command+"'\n    shutdown:\n      command: '"+command+"'\n")
		for field, got := range map[string]string{"exec.command": spec.Exec.Command, "shutdown.command": spec.Shutdown.Command} {
			if !strings.EqualFold(got, want) {
				t.Errorf("%s %q resolved to %q, want %q", field, command, got, want)
			}
		}
	}
}

// 查找的是进程的工作目录，而不是配置文件所在目录或控制器的当前目录。
func TestCommandWithoutExtensionUsesProcessWorkingDirectory(t *testing.T) {
	base := t.TempDir()
	touch(t, base, "server.exe") // 配置文件旁边的同名程序不是要启动的那个
	want := touch(t, base, "apps", "web", "server.exe")
	spec := mustLoadProcess(t, base, "    exec:\n      command: server\n      workingDirectory: apps/web\n")
	if !strings.EqualFold(spec.Exec.Command, want) {
		t.Errorf("command = %q, want %q", spec.Exec.Command, want)
	}
	if spec.Exec.WorkingDir != filepath.Join(base, "apps", "web") {
		t.Errorf("workingDirectory = %q", spec.Exec.WorkingDir)
	}
}

// 重新加载同一份配置得到的结果不变：否则 reload 会把没有改动的进程当作有变化而重启。
func TestCommandWithoutExtensionIsStableAcrossReloads(t *testing.T) {
	base := t.TempDir()
	touch(t, base, "server.exe")
	body := "    exec:\n      command: server\n"
	if first, second := mustLoadProcess(t, base, body), mustLoadProcess(t, base, body); !first.Equal(second) {
		t.Errorf("specs differ:\n%+v\n%+v", first, second)
	}
}
