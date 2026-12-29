package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 解析顺序：环境变量 → 内置变量 → 默认值。
func TestPlaceholderPrecedence(t *testing.T) {
	t.Chdir(t.TempDir())
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	resolver := NewPlaceholderResolver()
	resolve := func(text string) string {
		t.Helper()
		got, err := resolver.Resolve(text)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", text, err)
		}
		return got
	}
	if got := resolve("${user.dir:fallback}"); got != wd {
		t.Errorf("builtin must win over the default: %q, want %q", got, wd)
	}
	t.Setenv("user.dir", "from-env")
	if got := resolve("${user.dir}"); got != "from-env" {
		t.Errorf("environment must win over the builtin: %q", got)
	}
	if home, err := os.UserHomeDir(); err == nil && resolve("${user.home}") != home {
		t.Errorf("user.home = %q, want %q", resolve("${user.home}"), home)
	}
	if got, want := resolve("${file.separator}${path.separator}"), string(os.PathSeparator)+string(os.PathListSeparator); got != want {
		t.Errorf("separators = %q, want %q", got, want)
	}
	// 环境变量已设置但为空时取空串，不回退到默认值。
	t.Setenv("PROCCTL_TEST_EMPTY", "")
	if got := resolve("[${PROCCTL_TEST_EMPTY:default}]"); got != "[]" {
		t.Errorf("an empty but set variable = %q, want []", got)
	}
}

func TestPlaceholderSyntax(t *testing.T) {
	t.Setenv("PROCCTL_TEST_A", "1")
	t.Setenv("PROCCTL_TEST_B", "2")
	resolver := NewPlaceholderResolver()
	for text, want := range map[string]string{
		"":                                    "",
		"plain $HOME {x} $":                   "plain $HOME {x} $",
		"${PROCCTL_TEST_A}-${PROCCTL_TEST_B}": "1-2",
		`${PROCCTL_TEST_NONE:C:\logs\app}`:    `C:\logs\app`,
		"${PROCCTL_TEST_NONE:http://h:80/x}":  "http://h:80/x",
		"${unterminated":                      "${unterminated",
		"${LATEST_SEMANTIC_VERSION}":          "${LATEST_SEMANTIC_VERSION}",
		"${LATEST_SEMANTIC_VERSION:1.0.0}":    "1.0.0",
	} {
		if got, err := resolver.Resolve(text); err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", text, got, err, want)
		}
	}
	// 嵌套写法会得到残缺的结果：无论外层变量是否存在都要报错。
	for _, text := range []string{"${PROCCTL_TEST_NONE:${PROCCTL_TEST_A}}", "${PROCCTL_TEST_A:${PROCCTL_TEST_B:x}}/logs", "${PROCCTL_TEST_NONE:${LATEST_SEMANTIC_VERSION}}"} {
		if got, err := resolver.Resolve(text); err == nil || !strings.Contains(err.Error(), "不能再使用占位符") {
			t.Errorf("Resolve(%q) = %q, %v", text, got, err)
		}
	}
	// 多个未知占位符时报告第一个，便于按顺序修正。
	if _, err := resolver.Resolve("${PROCCTL_TEST_X} ${PROCCTL_TEST_Y}"); err == nil || !strings.Contains(err.Error(), "PROCCTL_TEST_X") {
		t.Errorf("error = %v, want it to name PROCCTL_TEST_X", err)
	}
}

// 未加引号的占位符按解析结果推断类型，可用于布尔、整数和时长字段。
func TestPlaceholdersInTypedFields(t *testing.T) {
	t.Setenv("PROCCTL_TEST_BOOL", "false")
	t.Setenv("PROCCTL_TEST_INT", "12")
	t.Setenv("PROCCTL_TEST_DURATION", "3s")
	t.Setenv("PROCCTL_TEST_TRICKY", "a: b # c")
	t.Setenv("PROCCTL_TEST_KEY", "MODE")
	spec := mustLoadProcess(t, t.TempDir(), `    autoStart: ${PROCCTL_TEST_BOOL}
    priority: ${PROCCTL_TEST_INT}
    exec:
      command: server
      args:
        - ${PROCCTL_TEST_INT}
        - ${PROCCTL_TEST_TRICKY}
        - "${PROCCTL_TEST_BOOL}"
      environment:
        ${PROCCTL_TEST_KEY}: ${PROCCTL_TEST_BOOL}
        EMPTY: ${PROCCTL_TEST_NONE:}
    shutdown:
      timeout: ${PROCCTL_TEST_DURATION}
`)
	if spec.AutoStart || spec.Priority != 12 || spec.Shutdown.Timeout.String() != "3s" {
		t.Errorf("typed fields: autoStart=%v priority=%d timeout=%s", spec.AutoStart, spec.Priority, spec.Shutdown.Timeout)
	}
	// 环境变量的值里带 YAML 元字符时仍是普通文本，不能改变配置结构。
	if got := strings.Join(spec.Exec.Args, "|"); got != "12|a: b # c|false" {
		t.Errorf("args = %q", got)
	}
	if spec.Exec.Environment["MODE"] != "false" || spec.Exec.Environment["EMPTY"] != "" || len(spec.Exec.Environment) != 2 {
		t.Errorf("environment = %q", spec.Exec.Environment)
	}
}

func TestLoaderFailsOnUnknownPlaceholder(t *testing.T) {
	_, err := loadProcess(t, t.TempDir(), "    exec:\n      command: server\n      args: ['${PROCCTL_TEST_UNDEFINED}']\n")
	if err == nil || !strings.Contains(err.Error(), "PROCCTL_TEST_UNDEFINED") {
		t.Fatalf("error = %v, want it to name the placeholder", err)
	}
}

// ${LATEST_SEMANTIC_VERSION} 可用于命令、参数、环境变量和关闭命令，都以工作目录为查找范围。
func TestLatestVersionInEveryDocumentedField(t *testing.T) {
	base := t.TempDir()
	for _, version := range []string{"1.9.0", "1.10.0"} {
		for _, pattern := range []string{"run-%.exe", "app-%.jar", "stop-%.exe", "env-%.cfg"} {
			touch(t, base, "app", strings.Replace(pattern, "%", version, 1))
		}
	}
	spec := mustLoadProcess(t, base, `    exec:
      command: run-${LATEST_SEMANTIC_VERSION}.exe
      args: [-jar, "app-${LATEST_SEMANTIC_VERSION}.jar"]
      workingDirectory: app
      environment:
        CONFIG: env-${LATEST_SEMANTIC_VERSION}.cfg
    shutdown:
      command: stop-${LATEST_SEMANTIC_VERSION}.exe
      args: ["app-${LATEST_SEMANTIC_VERSION}.jar"]
`)
	dir := filepath.Join(base, "app")
	for field, pair := range map[string][2]string{
		"command":       {spec.Exec.Command, filepath.Join(dir, "run-1.10.0.exe")},
		"args":          {spec.Exec.Args[1], "app-1.10.0.jar"},
		"environment":   {spec.Exec.Environment["CONFIG"], "env-1.10.0.cfg"},
		"shutdown":      {spec.Shutdown.Command, filepath.Join(dir, "stop-1.10.0.exe")},
		"shutdown.args": {spec.Shutdown.Args[0], "app-1.10.0.jar"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", field, pair[0], pair[1])
		}
	}
}

// 放入新版本后重新加载必须得到不同的配置，reload 据此识别需要重启的进程。
func TestReloadingPicksUpNewVersion(t *testing.T) {
	base := t.TempDir()
	body := "    exec:\n      command: java\n      args: [\"app-${LATEST_SEMANTIC_VERSION}.jar\"]\n"
	touch(t, base, "app-1.0.0.jar")
	before := mustLoadProcess(t, base, body)
	touch(t, base, "app-1.0.1.jar")
	after := mustLoadProcess(t, base, body)
	if after.Exec.Args[0] != "app-1.0.1.jar" || before.Equal(after) {
		t.Fatalf("new version not detected: before=%q after=%q", before.Exec.Args, after.Exec.Args)
	}
}

// 找不到匹配的文件时保留原文继续加载：一个进程缺文件不应让整份配置失效。
func TestUnresolvableLatestVersionKeepsText(t *testing.T) {
	const pattern = "app-${LATEST_SEMANTIC_VERSION}.jar"
	base := t.TempDir()
	touch(t, base, "app-beta.jar")
	if err := os.Mkdir(filepath.Join(base, "app-3.0.0.jar"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := mustLoadProcess(t, base, "    exec:\n      command: java\n      args: [\""+pattern+"\"]\n")
	if spec.Exec.Args[0] != pattern {
		t.Fatalf("args = %q, want the original text", spec.Exec.Args)
	}
	resolver := NewPlaceholderResolver()
	for _, dir := range []string{"", filepath.Join(base, "missing"), filepath.Join(base, "app-beta.jar")} {
		if got, err := resolver.ResolveLatestSemanticVersion(pattern, dir); err == nil {
			t.Errorf("directory %q: resolved to %q", dir, got)
		}
	}
	if got, err := resolver.ResolveLatestSemanticVersion("no placeholder", ""); err != nil || got != "no placeholder" {
		t.Errorf("text without placeholder = %q, %v", got, err)
	}
}

func TestSemanticVersionOrdering(t *testing.T) {
	ascending := []string{"0.0.9", "0.1.0", "1.0.0", "1.0.0.0", "1.0.0.1", "1.0.2", "1.0.10", "1.2.0", "2.0.0", "10.0.0"}
	for i := range ascending {
		left, err := parseSemanticVersion(ascending[i])
		if err != nil {
			t.Fatal(err)
		}
		if left.String() != ascending[i] {
			t.Errorf("String() = %q, want %q", left.String(), ascending[i])
		}
		for j := range ascending {
			right, _ := parseSemanticVersion(ascending[j])
			if left.less(right) != (i < j) {
				t.Errorf("%s < %s = %v, want %v", ascending[i], ascending[j], left.less(right), i < j)
			}
		}
	}
	for _, text := range []string{"", "1", "1.2", "1.2.3.4.5", "v1.2.3", "1.2.3-beta", "1.2.x", " 1.2.3"} {
		if _, err := parseSemanticVersion(text); err == nil {
			t.Errorf("%q should not be a version", text)
		}
	}
}

// 没有找到匹配文件的配置能被识别出来，重载据此避免用它替换正在运行的实例。
func TestNewlyUnresolvedVersionIsReported(t *testing.T) {
	const version = "${LATEST_SEMANTIC_VERSION}"
	base := t.TempDir()
	touch(t, base, "app-1.0.0.jar")
	for name, tc := range map[string]struct{ body, want string }{
		"no placeholder": {minimalExec, ""},
		"resolved":       {"    exec: {command: java, args: ['app-" + version + ".jar']}\n", ""},
		"command":        {"    exec: {command: 'run-" + version + ".exe'}\n", "run-" + version + ".exe"},
		"args":           {"    exec: {command: java, args: [-jar, 'lib-" + version + ".jar']}\n", "lib-" + version + ".jar"},
		"working directory": {
			"    exec: {command: java, workingDirectory: 'release-" + version + "'}\n", "release-" + version},
		"environment": {
			"    exec: {command: java, environment: {A: plain, B: 'env-" + version + ".cfg'}}\n", "env-" + version + ".cfg"},
		"shutdown command": {minimalExec + "    shutdown: {command: 'stop-" + version + ".exe'}\n", "stop-" + version + ".exe"},
		"shutdown args":    {minimalExec + "    shutdown: {command: stop, args: ['x-" + version + ".jar']}\n", "x-" + version + ".jar"},
		// 输出文件由实例启动时创建，名字里带着原文也不影响启动。
		"output": {minimalExec + "    output: {redirect: true, stdoutFile: 'out-" + version + ".log'}\n", ""},
	} {
		got := mustLoadProcess(t, base, tc.body).NewlyUnresolvedVersion(ProcessSpec{})
		if (tc.want == "") != (got == "") || !strings.HasSuffix(got, tc.want) {
			t.Errorf("%s: unresolved = %q, want it to end with %q", name, got, tc.want)
		}
	}
}

// 只看这次变化新造成的：原来就没有解析的配置项不应妨碍重载，也不能掩盖另一项刚刚失效。
func TestNewlyUnresolvedVersionComparesEachField(t *testing.T) {
	const jar, conf, other = "app-${LATEST_SEMANTIC_VERSION}.jar", "conf-${LATEST_SEMANTIC_VERSION}.d", "lib-${LATEST_SEMANTIC_VERSION}.jar"
	spec := func(env string, args ...string) ProcessSpec {
		return ProcessSpec{Exec: ExecSpec{Command: "java", Args: args, Environment: map[string]string{"CONF": env}}}
	}
	for name, tc := range map[string]struct {
		before, after ProcessSpec
		want          string
	}{
		"all resolved":                     {spec("conf-1.0.0.d", "app-1.0.0.jar"), spec("conf-1.1.0.d", "app-1.1.0.jar"), ""},
		"one field breaks":                 {spec("conf-1.0.0.d", "app-1.0.0.jar"), spec("conf-1.0.0.d", jar), jar},
		"another field was already broken": {spec(conf, "app-1.0.0.jar"), spec(conf, jar), jar},
		"already broken":                   {spec(conf, jar), spec(conf, jar), ""},
		"already broken, argument moved":   {spec("", jar), spec("", "-v", jar), ""},
		"already broken, text changed":     {spec("", jar), spec("", other), ""},
		"resolved again":                   {spec(conf, jar), spec("conf-1.0.0.d", "app-1.0.0.jar"), ""},
	} {
		if got := tc.after.NewlyUnresolvedVersion(tc.before); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
