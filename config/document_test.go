package config

import (
	"strings"
	"testing"
)

const validDocument = "version: 2\nprocesses:\n  - name: a\n    exec: {command: dummy}\n"

// 只有第一个 YAML 文档会生效：之后还有内容时必须报错，否则写在那里的进程会被无声地忽略。
func TestLoadAcceptsSingleDocumentOnly(t *testing.T) {
	for name, tc := range map[string]struct{ content, message string }{
		"leading marker":          {"---\n" + validDocument, ""},
		"trailing marker":         {validDocument + "---\n", ""},
		"document end marker":     {validDocument + "...\n", ""},
		"trailing comment":        {validDocument + "---\n# 说明\n", ""},
		"second document":         {validDocument + "---\nprocesses:\n  - name: b\n    exec: {command: dummy}\n", "只能包含一个 YAML 文档：第 6 行"},
		"third document":          {validDocument + "---\n---\nname: b\n", "第 7 行"},
		"scalar document":         {validDocument + "---\nabc\n", "只能包含一个 YAML 文档"},
		"broken second document":  {validDocument + "---\nprocesses: [\n", "解析配置文件失败"},
		"content after separator": {validDocument + "--- {name: b}\n", "只能包含一个 YAML 文档"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := NewConfigLoader().loadConfigAt(tc.content, t.TempDir())
			if tc.message == "" {
				if err != nil || len(cfg.Specs) != 1 {
					t.Fatalf("config = %+v, %v", cfg, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.message)
			}
		})
	}
}

// 每种 version 问题都要说清真正的原因：写了但写错的，不能提示"缺少 version"。
func TestLoadExplainsVersionProblems(t *testing.T) {
	const processes = "processes:\n  - name: a\n    exec: {command: dummy}\n"
	for name, tc := range map[string]struct{ content, message string }{
		"missing":     {processes, "缺少 version"},
		"null":        {"version:\n" + processes, "缺少 version"},
		"quoted":      {"version: \"2\"\n" + processes, "第 1 行的 version 无效：应为整数 2（不加引号）"},
		"text":        {"# 说明\nversion: two\n" + processes, "第 2 行的 version 无效"},
		"fraction":    {"version: 2.5\n" + processes, "version 无效"},
		"list":        {"version: [2]\n" + processes, "version 无效"},
		"zero":        {"version: 0\n" + processes, "不支持的配置版本: 0"},
		"older":       {"version: 1\n" + processes, "不支持的配置版本: 1"},
		"newer":       {"version: 3\n" + processes, "不支持的配置版本: 3"},
		"list as top": {"- version: 2\n", "缺少 version"},
		"duplicated":  {"version: 2\nversion: 2\n" + processes, "already defined at line 1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewConfigLoader().loadConfigAt(tc.content, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.message)
			}
		})
	}
	// version 可以写在任意位置。
	if _, err := NewConfigLoader().loadConfigAt(processes+"version: 2\n", t.TempDir()); err != nil {
		t.Error(err)
	}
}

// 整数字段写了小数时报错，而不是截断：maxAttempts: 0.5 变成 0 就成了"不重启"。
func TestLoadRejectsFractionalIntegers(t *testing.T) {
	load := func(fields string) (*ControllerConfig, error) {
		return NewConfigLoader().loadConfigAt(validDocument+fields, t.TempDir())
	}
	for _, fields := range []string{
		"    priority: 1.5\n",
		"    restart: {maxAttempts: 0.5}\n",
		"    restart: {maxAttempts: abc}\n",
		"    restart: {maxAttempts: \"3\"}\n",
		"    restart: {maxAttempts: [3]}\n",
		"    health: {type: tcp, address: '127.0.0.1:80', failureThreshold: 3.7}\n",
		"    output: {maxBackups: 1.2}\n",
	} {
		if _, err := load(fields); err == nil || !strings.Contains(err.Error(), "应为整数") {
			t.Errorf("%s: error = %v", strings.TrimSpace(fields), err)
		}
	}
	t.Setenv("ATTEMPTS", "4")
	cfg, err := load("    priority: 7\n    restart:\n      maxAttempts: ${ATTEMPTS}\n    health: {type: tcp, address: '127.0.0.1:80', failureThreshold: 3}\n    output: {maxBackups: 2}\n")
	if err != nil {
		t.Fatal(err)
	}
	if spec := cfg.Specs[0]; spec.Priority != 7 || spec.Restart.MaxAttempts != 4 || spec.Health.FailureThreshold != 3 || spec.Output.MaxBackups != 2 {
		t.Errorf("spec = %+v", spec)
	}
}
