package service

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"procctl/internal/app"
)

func unitValue(t *testing.T, unit, key string) string {
	t.Helper()
	for _, line := range strings.Split(unit, "\n") {
		if value, ok := strings.CutPrefix(line, key+"="); ok {
			return value
		}
	}
	t.Fatalf("unit 缺少 %s:\n%s", key, unit)
	return ""
}

// systemd 默认的 KillMode=control-group 会把 SIGTERM 同时发给 cgroup 内全部进程，
// 受管进程与 procctl 同时收到信号，依赖逆序关闭和 shutdown.command 都会失效。
func TestSystemdUnitLeavesOrderedShutdownToController(t *testing.T) {
	unit := buildSystemdUnit("/opt/product", "/opt/product/procctl", "/opt/product/processes.yml")
	if got := unitValue(t, unit, "KillMode"); got != "mixed" {
		t.Fatalf("KillMode = %q, want mixed", got)
	}
	timeout, err := strconv.Atoi(unitValue(t, unit, "TimeoutStopSec"))
	if err != nil {
		t.Fatalf("TimeoutStopSec 不是整数秒: %v", err)
	}
	if budget := app.ShutdownBudget; time.Duration(timeout)*time.Second <= budget {
		t.Fatalf("TimeoutStopSec = %ds，必须大于控制器优雅关闭预算 %s", timeout, budget)
	}
}

func TestSystemdUnitQuotesPathsAndEscapesSpecifiers(t *testing.T) {
	unit := buildSystemdUnit(`/opt/my product 100%`, `/opt/my product 100%/procctl`, `/opt/my product 100%/a "b".yml`)
	if got, want := unitValue(t, unit, "WorkingDirectory"), `/opt/my product 100%%`; got != want {
		t.Fatalf("WorkingDirectory = %q, want %q", got, want)
	}
	want := `"/opt/my product 100%%/procctl" "/opt/my product 100%%/a \"b\".yml" --daemon`
	if got := unitValue(t, unit, "ExecStart"); got != want {
		t.Fatalf("ExecStart = %q, want %q", got, want)
	}
	for _, section := range []string{"[Unit]", "[Service]", "[Install]"} {
		if !strings.Contains(unit, section+"\n") {
			t.Fatalf("unit 缺少 %s 段:\n%s", section, unit)
		}
	}
}

// systemd 会展开 ExecStart 参数中的 $VAR，配置路径里的 "$" 要写成 "$$"；
// 可执行文件路径不做变量展开，写成 "$$" 反而找不到文件。
func TestSystemdUnitEscapesVariablesInArguments(t *testing.T) {
	unit := buildSystemdUnit("/opt/a$HOME", "/opt/a$HOME/procctl", "/opt/a$HOME/processes.yml")
	want := `"/opt/a$HOME/procctl" "/opt/a$$HOME/processes.yml" --daemon`
	if got := unitValue(t, unit, "ExecStart"); got != want {
		t.Fatalf("ExecStart = %q, want %q", got, want)
	}
	if got := unitValue(t, unit, "WorkingDirectory"); got != "/opt/a$HOME" {
		t.Fatalf("WorkingDirectory = %q", got)
	}
}

// 判断某个同名 unit 是否属于当前产品目录时，要能从生成的 unit 中还原出原始目录。
func TestSystemdUnitWorkingDirectoryRoundTrip(t *testing.T) {
	for _, dir := range []string{"/opt/product", "/opt/my product", "/opt/100%_ready"} {
		unit := buildSystemdUnit(dir, dir+"/procctl", dir+"/processes.yml")
		got, ok := systemdUnitWorkingDirectory(unit)
		if !ok || got != dir {
			t.Fatalf("systemdUnitWorkingDirectory = %q, %v; want %q", got, ok, dir)
		}
	}
	if _, ok := systemdUnitWorkingDirectory("[Service]\nExecStart=/bin/true\n"); ok {
		t.Fatal("unit without WorkingDirectory must not be attributed to any product directory")
	}
}

// 服务停不下来时不能删除 unit：控制器会变成无人管理的进程，也无法再用 systemctl 停止它。
func TestRemoveSystemdUnit(t *testing.T) {
	failure := errors.New("exit status 1")
	for name, tc := range map[string]struct {
		disableErr error
		state      string
		unitExists bool
		removed    bool
		calls      string
	}{
		"stopped":                        {unitExists: true, removed: true, calls: "disable --now app; daemon-reload"},
		"unit already gone":              {removed: true, calls: "disable --now app; daemon-reload"},
		"still running":                  {disableErr: failure, state: "active\n", unitExists: true, calls: "disable --now app; is-active app"},
		"still stopping":                 {disableErr: failure, state: "deactivating\n", unitExists: true, calls: "disable --now app; is-active app"},
		"stopped but not fully disabled": {disableErr: failure, state: "inactive\n", unitExists: true, removed: true, calls: "disable --now app; is-active app; daemon-reload"},
		"stopped with a failure":         {disableErr: failure, state: "failed\n", unitExists: true, removed: true, calls: "disable --now app; is-active app; daemon-reload"},
		"systemd is not running":         {disableErr: failure, state: "System has not been booted with systemd as init system", unitExists: true, removed: true, calls: "disable --now app; is-active app; daemon-reload"},
	} {
		t.Run(name, func(t *testing.T) {
			unit := filepath.Join(t.TempDir(), "app.service")
			if tc.unitExists {
				if err := os.WriteFile(unit, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var calls []string
			code := removeSystemdUnit("app", unit, func(args ...string) ([]byte, error) {
				calls = append(calls, strings.Join(args, " "))
				switch args[0] {
				case "disable":
					return nil, tc.disableErr
				case "is-active":
					return []byte(tc.state), failure
				}
				return nil, nil
			})
			if _, err := os.Stat(unit); os.IsNotExist(err) != tc.removed || (code == 0) != tc.removed {
				t.Errorf("exit code = %d, stat = %v; want removed = %v", code, err, tc.removed)
			}
			if got := strings.Join(calls, "; "); got != tc.calls {
				t.Errorf("systemctl calls = %q, want %q", got, tc.calls)
			}
		})
	}
}

// unit 文件删不掉时必须报告失败，不能声称已经卸载。
func TestRemoveSystemdUnitReportsFailure(t *testing.T) {
	unit := filepath.Join(t.TempDir(), "app.service")
	if err := os.MkdirAll(filepath.Join(unit, "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code := removeSystemdUnit("app", unit, func(...string) ([]byte, error) { return nil, nil }); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}
