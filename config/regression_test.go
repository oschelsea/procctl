package config

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// 版本号含前导零（按日期编号很常见）时，解析结果必须是真实存在的文件名。
func TestLatestVersionKeepsLeadingZeros(t *testing.T) {
	dir := t.TempDir()
	touch(t, dir, "app-2023.12.31.jar")
	want := filepath.Base(touch(t, dir, "app-2024.01.15.jar"))
	got, err := NewPlaceholderResolver().ResolveLatestSemanticVersion("app-${LATEST_SEMANTIC_VERSION}.jar", dir)
	if err != nil || got != want {
		t.Fatalf("resolved to %q, %v; want the existing file %q", got, err, want)
	}
}

// 按时间戳编号的段超出整数范围，仍要按数值大小比较；数值相等、写法不同时选择结果固定。
func TestLatestVersionComparesLongAndEqualNumbers(t *testing.T) {
	for want, others := range map[string][]string{
		"1.0.20240115103000123457": {"1.0.20240115103000123456", "1.0.9999999999999999999", "1.0.7"},
		"1.0.10":                   {"1.0.09", "1.0.9"},
		"1.2.3":                    {"1.02.3", "1.2.03"},
		"0.0.1":                    {"0.0.0", "0.00.0"},
	} {
		dir := t.TempDir()
		for _, version := range append(others, want) {
			touch(t, dir, "app-"+version+".jar")
		}
		got, err := NewPlaceholderResolver().ResolveLatestSemanticVersion("app-${LATEST_SEMANTIC_VERSION}.jar", dir)
		if err != nil || got != "app-"+want+".jar" {
			t.Errorf("among %v and %s: resolved to %q, %v", others, want, got, err)
		}
	}
}

// 解析为空串的占位符仍是一个参数：丢掉它会让后面的参数整体前移。
func TestEmptyPlaceholderStaysAnArgument(t *testing.T) {
	spec := mustLoadProcess(t, t.TempDir(), `    exec:
      command: server
      args:
        - --password
        - ${PROCCTL_TEST_NONE:}
        - --port
`)
	if len(spec.Exec.Args) != 3 || spec.Exec.Args[1] != "" {
		t.Fatalf("args = %q, want [--password \"\" --port]", spec.Exec.Args)
	}
}

// 变量的值恰好是 null 或 ~ 时也是普通文本；数值字段的占位符解析为空则仍表示"未配置"，取默认值。
func TestNullLikePlaceholderValues(t *testing.T) {
	t.Setenv("PROCCTL_TEST_NULL", "null")
	t.Setenv("PROCCTL_TEST_TILDE", "~")
	spec := mustLoadProcess(t, t.TempDir(), `    exec:
      command: server
      args:
        - -a
        - ${PROCCTL_TEST_NULL}
        - ${PROCCTL_TEST_TILDE}
        - "${PROCCTL_TEST_NONE:}"
        - -b
    restart:
      maxAttempts: ${PROCCTL_TEST_NONE:}
`)
	if got := strings.Join(spec.Exec.Args, "|"); got != "-a|null|~||-b" {
		t.Errorf("args = %q", got)
	}
	if spec.Restart.MaxAttempts != defaultMaxAttempts {
		t.Errorf("maxAttempts = %d, want the default", spec.Restart.MaxAttempts)
	}
}

// 报错中的行号要对应用户的文件，否则在长配置里会把人引到错误的位置。
// 带引号的占位符解析为空，与不带引号时相同：表示"未配置"，取默认值，而不是使整份配置无法加载。
// 引用这些占位符的别名在列表中仍是一个空字符串，在映射中仍是"未配置"。
func TestBlankPlaceholdersWithQuotesAndAliases(t *testing.T) {
	spec := mustLoadProcess(t, t.TempDir(), `    priority: "${PROCCTL_TEST_NONE:}"
    autoStart: '${PROCCTL_TEST_NONE:}'
    exec:
      command: server
      environment:
        SECRET: &secret "${PROCCTL_TEST_NONE:}"
        BARE: &bare ${PROCCTL_TEST_NONE:}
      args: [-a, *secret, -b, *bare, &item "${PROCCTL_TEST_NONE:}", -c]
    shutdown:
      timeout: *item
      args: [*item]
    restart:
      initialDelay: "${PROCCTL_TEST_NONE:}"
    output: {maxSize: "${PROCCTL_TEST_NONE:}"}
`)
	if got := strings.Join(spec.Exec.Args, "|"); got != "-a||-b|||-c" || len(spec.Shutdown.Args) != 1 {
		t.Errorf("args = %q, shutdown args = %q", spec.Exec.Args, spec.Shutdown.Args)
	}
	if value, ok := spec.Exec.Environment["SECRET"]; !ok || value != "" || len(spec.Exec.Environment) != 2 {
		t.Errorf("environment = %q", spec.Exec.Environment)
	}
	if !spec.AutoStart || spec.Priority != 0 || spec.Shutdown.Timeout != defaultShutdownTimeout ||
		spec.Restart.InitialDelay != defaultRestartInitialDelay || spec.Output.MaxSize != 0 {
		t.Errorf("defaults were not applied: %+v", spec)
	}
}

// 列表中没有写值的一项会被解码器丢弃，后面的参数随之前移：必须报错并指出位置。
func TestEmptyListItemIsRejected(t *testing.T) {
	for name, body := range map[string]string{
		"bare dash": "    exec:\n      command: server\n      args:\n        - --password\n        -\n        - --port\n",
		"tilde":     "    exec: {command: server, args: [a, ~]}\n",
		"null":      "    exec: {command: server}\n    shutdown: {args: [null]}\n",
		"alias":     "    displayName: &none\n    exec: {command: server, args: [*none]}\n",
		"keyword":   "    exec: {command: server}\n    cleanup: {commandLineKeywords: [~]}\n",
	} {
		if spec, err := loadProcess(t, t.TempDir(), body); err == nil || !strings.Contains(err.Error(), "列表中有一项没有值") {
			t.Errorf("%s: %+v, %v", name, spec, err)
		}
	}
	if spec := mustLoadProcess(t, t.TempDir(), "    exec: {command: server, args: [a, \"\", '']}\n"); len(spec.Exec.Args) != 3 {
		t.Errorf("explicit empty strings: args = %q", spec.Exec.Args)
	}
}

// 工作目录以分隔符结尾时，占位符所在的仍是最后一段。
func TestWorkingDirectoryWithTrailingSeparator(t *testing.T) {
	base := t.TempDir()
	touch(t, base, "app-1.2.0", "x")
	touch(t, base, "app-1.10.0", "x")
	for _, prefix := range []string{"", filepath.ToSlash(base) + "/"} {
		spec := mustLoadProcess(t, base, "    exec: {command: server, workingDirectory: '"+prefix+"app-${LATEST_SEMANTIC_VERSION}/'}\n")
		if want := filepath.Join(base, "app-1.10.0"); spec.Exec.WorkingDir != want {
			t.Errorf("workingDirectory = %q, want %q", spec.Exec.WorkingDir, want)
		}
	}
}

func TestUnknownFieldErrorPointsToSourceLine(t *testing.T) {
	content := "version: 2\n\n\nprocesses:\n\n  - name: api\n\n    exec: {command: server, args: [a, b]}\n\n    typo: 1\n"
	line := strings.Count(content[:strings.Index(content, "typo")], "\n") + 1
	_, err := NewConfigLoader().loadConfigAt(content, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("line %d: field typo", line)) {
		t.Fatalf("error = %v, want it to point to line %d", err, line)
	}
}

// 未知字段与类型错误一次全部报告，锚点中的错误只报告一次并指向锚点处。
func TestStrictDecodingReportsEveryProblem(t *testing.T) {
	_, err := NewConfigLoader().loadConfigAt(`# 注释
version: 2
extra: 1

processes:
  - name: a
    exec: {command: server}
    restart: &shared
      policy: always
      polcy: never
  - name: b
    exec:
      command: server
      visibleConsole: maybe
    restart: *shared
  - name: c
    exec: {command: server}
    restart: {<<: *shared, jiter: 1}
`, t.TempDir())
	if err == nil {
		t.Fatal("invalid config was accepted")
	}
	message := err.Error()
	for _, want := range []string{"line 3: field extra", "line 10: field polcy", "line 14: ", "line 18: field jiter"} {
		if strings.Count(message, want) != 1 {
			t.Errorf("want %q exactly once in:\n%s", want, message)
		}
	}
}

// 合并键可以一次引入多个锚点（<<: [*a, *b]），其中的字段同样要检查拼写。
func TestMergeListFieldsAreChecked(t *testing.T) {
	load := func(second string) (*ControllerConfig, error) {
		return NewConfigLoader().loadConfigAt(`version: 2
processes:
  - name: a
    exec: {command: dummy}
    restart: &first {policy: always}
  - name: b
    exec: {command: dummy}
    restart: &second {`+second+`}
  - name: c
    exec: {command: dummy}
    restart:
      <<: [*first, *second]
`, t.TempDir())
	}
	cfg, err := load("maxAttempts: 3")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Specs[2].Restart; got.Policy != RestartAlways || got.MaxAttempts != 3 {
		t.Errorf("merged restart = %+v", got)
	}
	if _, err := load("maxAttempt: 3"); err == nil || !strings.Contains(err.Error(), "maxAttempt") {
		t.Errorf("misspelled field in a merged mapping: %v", err)
	}
}
