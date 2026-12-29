package config

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// loadProcess 加载只含一个进程 web-app 的配置；body 是进程条目内缩进 4 个空格的 YAML。
func loadProcess(t *testing.T, base, body string) (ProcessSpec, error) {
	t.Helper()
	cfg, err := NewConfigLoader().loadConfigAt("version: 2\nprocesses:\n  - name: web-app\n"+body, base)
	if err != nil {
		return ProcessSpec{}, err
	}
	return cfg.Specs[0], nil
}

func mustLoadProcess(t *testing.T, base, body string) ProcessSpec {
	t.Helper()
	spec, err := loadProcess(t, base, body)
	if err != nil {
		t.Fatalf("load failed: %v\n%s", err, body)
	}
	return spec
}

const minimalExec = "    exec:\n      command: server\n"

func touch(t *testing.T, elements ...string) string {
	t.Helper()
	path := filepath.Join(elements...)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// README 与 processes.yml 中承诺的全部默认值。
func TestLoaderAppliesDocumentedDefaults(t *testing.T) {
	base := t.TempDir()
	spec := mustLoadProcess(t, base, minimalExec+"    health:\n      address: 127.0.0.1:80\n")
	if !spec.Enabled || !spec.AutoStart || spec.Priority != 0 || spec.Exec.VisibleConsole {
		t.Errorf("process defaults: %+v", spec)
	}
	if spec.Exec.WorkingDir != base {
		t.Errorf("workingDirectory = %q, want the config directory %q", spec.Exec.WorkingDir, base)
	}
	wantRestart := RestartSpec{
		Policy: RestartOnFailure, MaxAttempts: -1, InitialDelay: time.Second, MaxDelay: 5 * time.Minute,
		Multiplier: 2, Jitter: 0.2, ResetAfter: time.Hour,
	}
	if spec.Restart != wantRestart {
		t.Errorf("restart defaults = %+v, want %+v", spec.Restart, wantRestart)
	}
	wantHealth := HealthSpec{
		Type: HealthTCP, Address: "127.0.0.1:80", InitialDelay: 10 * time.Second, Interval: 10 * time.Second,
		Timeout: 5 * time.Second, FailureThreshold: 6,
	}
	if spec.Health != wantHealth {
		t.Errorf("health defaults = %+v, want %+v", spec.Health, wantHealth)
	}
	if spec.Shutdown.Timeout != 5*time.Second || spec.Output.MaxBackups != 5 || spec.Output.MaxSize != 0 || spec.Output.Redirect {
		t.Errorf("shutdown/output defaults: %+v %+v", spec.Shutdown, spec.Output)
	}
}

func TestLoaderReadsExplicitFlags(t *testing.T) {
	spec := mustLoadProcess(t, t.TempDir(), minimalExec+`    enabled: false
    autoStart: false
    priority: -5
    displayName: 网站
    cleanup:
      byPort: true
      commandLineKeywords: [web, app]
    output:
      redirectErrorToStdout: true
`)
	if spec.Enabled || spec.AutoStart || spec.Priority != -5 || spec.DisplayName != "网站" {
		t.Errorf("explicit values were ignored: %+v", spec)
	}
	if !spec.Cleanup.ByPort || !reflect.DeepEqual(spec.Cleanup.CommandLineKeywords, []string{"web", "app"}) || !spec.Output.RedirectErrorToStdout {
		t.Errorf("cleanup/output = %+v %+v", spec.Cleanup, spec.Output)
	}
}

// <NAME>_ENABLED：连字符换成下划线并转大写；无效或为空时回退 YAML 的值。
func TestEnabledEnvironmentOverride(t *testing.T) {
	cases := []struct {
		env  string
		yaml string
		want bool
	}{
		{"false", "true", false}, {"0", "true", false}, {"true", "false", true}, {"1", "false", true},
		{"FALSE", "true", false}, {"yes", "false", false}, {"no", "true", true}, {"", "false", false}, {"", "true", true},
	}
	for _, tc := range cases {
		t.Run("env="+tc.env+"/yaml="+tc.yaml, func(t *testing.T) {
			t.Setenv("WEB_APP_ENABLED", tc.env)
			if got := mustLoadProcess(t, t.TempDir(), minimalExec+"    enabled: "+tc.yaml+"\n").Enabled; got != tc.want {
				t.Fatalf("enabled = %v, want %v", got, tc.want)
			}
		})
	}
}

// 相对路径以配置文件目录（工作目录）为基准，绝对路径保持原样。
func TestLoaderResolvesPaths(t *testing.T) {
	base := t.TempDir()
	absolute := filepath.Join(t.TempDir(), "abs.log")
	command := touch(t, base, "app", "bin", "server.exe")
	stop := touch(t, base, "app", "stop.exe")
	if err := os.MkdirAll(filepath.Join(base, "app", "folder"), 0755); err != nil {
		t.Fatal(err)
	}
	spec := mustLoadProcess(t, base, `    exec:
      command: bin/server.exe
      workingDirectory: ./app
    shutdown:
      command: stop.exe
    output:
      redirect: true
      stdoutFile: "  logs/out.log  "
      stderrFile: '`+absolute+`'
`)
	workDir := filepath.Join(base, "app")
	for field, pair := range map[string][2]string{
		"workingDirectory": {spec.Exec.WorkingDir, workDir},
		"exec.command":     {spec.Exec.Command, command},
		"shutdown.command": {spec.Shutdown.Command, stop},
		"stdoutFile":       {spec.Output.StdoutFile, filepath.Join(workDir, "logs", "out.log")},
		"stderrFile":       {spec.Output.StderrFile, absolute},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s = %q, want %q", field, pair[0], pair[1])
		}
	}

	// 工作目录下没有的命令交给 PATH 查找，不能拼成绝对路径；同名目录也不算命令文件。
	if got := resolveCommandPath("java", workDir); got != "java" {
		t.Errorf("command on PATH = %q, want java", got)
	}
	if got := resolveCommandPath("folder", workDir); got != "folder" {
		t.Errorf("directory was taken for a command: %q", got)
	}
	want := "tools/run.sh"
	if runtime.GOOS == "windows" {
		want = `tools\run.sh`
	}
	if got := resolveCommandPath("tools/run.sh", workDir); got != want {
		t.Errorf("missing relative command = %q, want %q", got, want)
	}
	if resolveCommandPath("", workDir) != "" || resolveOptionalPath("   ", workDir) != "" {
		t.Error("empty paths must stay empty")
	}
}

func TestDurationForms(t *testing.T) {
	valid := map[string]time.Duration{
		"750ms": 750 * time.Millisecond, "1500": 1500 * time.Millisecond, `"2000"`: 2 * time.Second,
		"1h30m": 90 * time.Minute, "1.5s": 1500 * time.Millisecond,
	}
	for text, want := range valid {
		if got := mustLoadProcess(t, t.TempDir(), minimalExec+"    shutdown:\n      timeout: "+text+"\n").Shutdown.Timeout; got != want {
			t.Errorf("timeout %s = %s, want %s", text, got, want)
		}
	}
	for _, text := range []string{"soon", "1.5", "10 s", "[1s]", "{a: 1}", "-9223372036854775808"} {
		if spec, err := loadProcess(t, t.TempDir(), minimalExec+"    shutdown:\n      timeout: "+text+"\n"); err == nil {
			t.Errorf("timeout %s was accepted as %s", text, spec.Shutdown.Timeout)
		}
	}
}

func TestByteSizeRejectsMalformedValues(t *testing.T) {
	for _, text := range []string{"MB", "1..5MB", "0x10", "10 XB", "[1]", "{a: 1}", "9999999999GB", "NaN", "Inf"} {
		if spec, err := loadProcess(t, t.TempDir(), minimalExec+"    output:\n      maxSize: "+text+"\n"); err == nil {
			t.Errorf("maxSize %s was accepted as %d", text, spec.Output.MaxSize)
		}
	}
}

func TestLoaderRejectsMalformedFiles(t *testing.T) {
	cases := map[string]struct{ content, want string }{
		"empty":                 {"", "为空"},
		"only comments":         {"# nothing here\n", "为空"},
		"syntax error":          {"version: 2\nprocesses: [\n", "解析配置文件失败"},
		"top level list":        {"- version: 2\n", "version"},
		"non-numeric version":   {"version: two\n", "version"},
		"newer version":         {"version: 3\n", "不支持的配置版本: 3"},
		"no processes":          {"version: 2\n", "列表不能为空"},
		"empty process list":    {"version: 2\nprocesses: []\n", "列表不能为空"},
		"unknown top level key": {"version: 2\nservices: []\n", "services"},
		"unknown process key":   {"version: 2\nprocesses:\n  - name: a\n    comand: x\n", "comand"},
		"duplicate key":         {"version: 2\nprocesses:\n  - name: a\n    name: b\n", "already defined"},
		"wrong type":            {"version: 2\nprocesses:\n  - name: a\n    priority: high\n", "解析配置文件失败"},
		"missing name":          {"version: 2\nprocesses:\n  - exec: {command: x}\n", "名称不能为空"},
		"missing command":       {"version: 2\nprocesses:\n  - name: a\n", "命令不能为空"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewConfigLoader().loadConfigAt(tc.content, t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestLoadFromFileReportsUnreadablePath(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.yml")
	if _, err := NewConfigLoader().LoadFromFile(missing); err == nil || !strings.Contains(err.Error(), "配置文件不存在: "+missing) {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := NewConfigLoader().LoadFromFile(dir); err == nil || !strings.Contains(err.Error(), "加载配置文件失败") {
		t.Fatalf("directory instead of a file: %v", err)
	}
}

// 相对路径传入的配置文件仍以它自己所在的目录为基准，而不是当前目录。
func TestLoadFromFileUsesConfigDirectoryAsBase(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "conf", "p.yml")
	touch(t, path)
	if err := os.WriteFile(path, []byte("version: 2\nprocesses:\n  - name: a\n    exec:\n      command: server\n      workingDirectory: run\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	cfg, err := NewConfigLoader().LoadFromFile(filepath.Join("conf", "p.yml"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := filepath.EvalSymlinks(filepath.Dir(cfg.Specs[0].Exec.WorkingDir))
	want, _ := filepath.EvalSymlinks(filepath.Join(root, "conf"))
	if got != want || filepath.Base(cfg.Specs[0].Exec.WorkingDir) != "run" {
		t.Fatalf("workingDirectory = %q, want run under %q", cfg.Specs[0].Exec.WorkingDir, want)
	}
}

// YAML 锚点与合并键可用于复用配置，占位符在锚点处解析一次后对所有引用生效。
func TestLoaderSupportsAnchorsAndMergeKeys(t *testing.T) {
	t.Setenv("PROCCTL_TEST_POLICY", "always")
	cfg, err := NewConfigLoader().loadConfigAt(`
version: 2
processes:
  - name: a
    exec: {command: server}
    restart: &shared
      policy: ${PROCCTL_TEST_POLICY}
      maxAttempts: 7
  - name: b
    exec: {command: server}
    restart:
      <<: *shared
      maxAttempts: 9
`, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a, b := cfg.Specs[0].Restart, cfg.Specs[1].Restart
	if a.Policy != RestartAlways || a.MaxAttempts != 7 || b.Policy != RestartAlways || b.MaxAttempts != 9 {
		t.Fatalf("anchors were not expanded: a=%+v b=%+v", a, b)
	}
}
