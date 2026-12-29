package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// linkDir 让 link 指向目录 target。Windows 上创建符号链接需要特权，改用不需要特权的目录联接。
func linkDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return
	}
	if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v\n%s", err, output)
	}
}

// 用链接指向新版本目录是常见的部署方式。链接按目标的种类参与匹配：忽略它会悄悄启动旧版本。
func TestLatestVersionFollowsLinks(t *testing.T) {
	const pattern = "app-${LATEST_SEMANTIC_VERSION}"
	base, releases := t.TempDir(), t.TempDir()
	for _, dir := range []string{filepath.Join(base, "app-1.0.0"), filepath.Join(releases, "two"), filepath.Join(releases, "gone")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	linkDir(t, filepath.Join(releases, "two"), filepath.Join(base, "app-2.0.0"))
	linkDir(t, filepath.Join(releases, "gone"), filepath.Join(base, "app-3.0.0"))
	if err := os.Remove(filepath.Join(releases, "gone")); err != nil {
		t.Fatal(err)
	}
	spec := mustLoadProcess(t, base, "    exec: {command: server, workingDirectory: '"+pattern+"'}\n")
	if want := filepath.Join(base, "app-2.0.0"); spec.Exec.WorkingDir != want {
		t.Errorf("working directory = %q, want %q", spec.Exec.WorkingDir, want)
	}

	// 参数只匹配文件：指向目录的链接和失效的链接都不能当成文件。
	resolver := NewPlaceholderResolver()
	if got, err := resolver.ResolveLatestSemanticVersion(pattern, base); err == nil {
		t.Errorf("a directory link was matched as a file: %q", got)
	}
	touch(t, base, "app-0.9.0")
	if got, err := resolver.ResolveLatestSemanticVersion(pattern, base); err != nil || got != "app-0.9.0" {
		t.Errorf("file = %q, %v; want app-0.9.0", got, err)
	}

	jar := filepath.Join(releases, "build.jar")
	touch(t, releases, "build.jar")
	touch(t, base, "lib-1.0.0.jar")
	if err := os.Symlink(jar, filepath.Join(base, "lib-2.0.0.jar")); err != nil {
		t.Logf("无法创建文件符号链接，跳过这一项: %v", err)
		return
	}
	if got, err := resolver.ResolveLatestSemanticVersion("lib-${LATEST_SEMANTIC_VERSION}.jar", base); err != nil || got != "lib-2.0.0.jar" {
		t.Errorf("file link = %q, %v; want lib-2.0.0.jar", got, err)
	}
}

// yaml 库在这类内容上会 panic；写错的配置必须得到带行号的错误，而不是让控制器带着堆栈退出。
func TestMalformedMergeKeyIsAnError(t *testing.T) {
	for name, content := range map[string]string{
		"merge with a mapping key": "version: 2\nprocesses:\n  - {<<: 00, {}}\n",
		"nested":                   "version: 2\nprocesses:\n  - name: web\n    exec: {<<: text, [a]: b, {c: d}: e, command: x}\n",
	} {
		config, err := NewConfigLoader().loadConfigAt(content, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "解析配置文件失败") {
			t.Errorf("%s: config = %+v, err = %v", name, config, err)
		}
	}
}
