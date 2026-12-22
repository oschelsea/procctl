package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func fullyPopulatedSpec() ProcessSpec {
	return ProcessSpec{
		Name:         "svc",
		DisplayName:  "服务",
		Enabled:      true,
		Priority:     3,
		AutoStart:    true,
		Dependencies: []string{"db"},
		Exec: ExecSpec{
			Command:        "/opt/svc/run",
			Args:           []string{"--port", "8080"},
			WorkingDir:     "/opt/svc",
			Environment:    map[string]string{"MODE": "prod"},
			VisibleConsole: true,
		},
		Restart: RestartSpec{
			Policy:       RestartOnFailure,
			MaxAttempts:  5,
			InitialDelay: time.Second,
			MaxDelay:     time.Minute,
			Multiplier:   2,
			Jitter:       0.1,
			ResetAfter:   time.Hour,
		},
		Health: HealthSpec{
			Type:             HealthHTTP,
			Address:          "127.0.0.1:8080",
			Path:             "/health",
			InitialDelay:     time.Second,
			StartPeriod:      30 * time.Second,
			Interval:         5 * time.Second,
			Timeout:          2 * time.Second,
			FailureThreshold: 3,
		},
		Shutdown: ShutdownSpec{Command: "/opt/svc/stop", Args: []string{"--now"}, Timeout: 10 * time.Second},
		Output: OutputSpec{
			Redirect:              true,
			StdoutFile:            "/var/log/svc/out.log",
			StderrFile:            "/var/log/svc/err.log",
			RedirectErrorToStdout: true,
			MaxSize:               1 << 20,
			MaxBackups:            3,
		},
		Cleanup: CleanupSpec{CommandLineKeywords: []string{"svc-main"}, ByPort: true},
	}
}

// mutateLeaf 把一个叶子字段改成不同的值；遇到不认识的类型时让测试失败，提醒补充。
func mutateLeaf(t *testing.T, path string, value reflect.Value) {
	t.Helper()
	switch value.Kind() {
	case reflect.String:
		value.SetString(value.String() + "-changed")
	case reflect.Bool:
		value.SetBool(!value.Bool())
	case reflect.Int, reflect.Int64:
		value.SetInt(value.Int() + 1)
	case reflect.Float64:
		value.SetFloat(value.Float() + 0.25)
	case reflect.Slice:
		value.Set(reflect.Append(value, reflect.ValueOf("extra")))
	case reflect.Map:
		value.SetMapIndex(reflect.ValueOf("EXTRA"), reflect.ValueOf("1"))
	default:
		t.Fatalf("字段 %s 的类型 %s 尚未被本测试覆盖", path, value.Kind())
	}
}

// 配置重载靠 Equal 判断进程是否需要重启：任何一个字段有变化都必须被识别出来，
// 否则改了配置的进程会被当作"未变更"而继续按旧配置运行。
func TestProcessSpecEqualDetectsEveryFieldChange(t *testing.T) {
	base := fullyPopulatedSpec()
	if !base.Equal(fullyPopulatedSpec()) {
		t.Fatal("内容相同的两份配置应当相等")
	}

	var walk func(path string, typ reflect.Type, index []int)
	walk = func(path string, typ reflect.Type, index []int) {
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			fieldPath := path + field.Name
			fieldIndex := append(append([]int(nil), index...), i)
			if field.Type.Kind() == reflect.Struct {
				walk(fieldPath+".", field.Type, fieldIndex)
				continue
			}
			changed := fullyPopulatedSpec()
			mutateLeaf(t, fieldPath, reflect.ValueOf(&changed).Elem().FieldByIndex(fieldIndex))
			if base.Equal(changed) {
				t.Errorf("字段 %s 改变后 Equal 仍返回 true", fieldPath)
			}
			if changed.Equal(base) {
				t.Errorf("字段 %s 改变后反向比较 Equal 仍返回 true", fieldPath)
			}
		}
	}
	walk("", reflect.TypeOf(base), nil)
}

func TestProcessSpecEqualIgnoresNilVersusEmptyCollections(t *testing.T) {
	left := fullyPopulatedSpec()
	left.Dependencies = nil
	left.Exec.Args = nil
	left.Exec.Environment = nil
	left.Shutdown.Args = nil
	left.Cleanup.CommandLineKeywords = nil
	right := left
	right.Dependencies = []string{}
	right.Exec.Args = []string{}
	right.Exec.Environment = map[string]string{}
	right.Shutdown.Args = []string{}
	right.Cleanup.CommandLineKeywords = []string{}
	if !left.Equal(right) || !right.Equal(left) {
		t.Fatal("nil 与空集合应视为相同配置")
	}
	if !left.Equal(left.Clone()) {
		t.Fatal("Clone 得到的副本应与原配置相等")
	}
}

// 同一个配置文件连续加载两次必须得到相等的配置，否则每次重载都会把所有进程当作"已变更"而重启。
func TestLoadingSameFileTwiceYieldsEqualSpecs(t *testing.T) {
	path := filepath.Join("..", "processes.yml")
	if _, err := os.Stat(path); err != nil {
		t.Skip("示例配置不存在")
	}
	first, err := NewConfigLoader().LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewConfigLoader().LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Specs) != len(second.Specs) {
		t.Fatalf("两次加载的进程数不同: %d / %d", len(first.Specs), len(second.Specs))
	}
	for i := range first.Specs {
		if !first.Specs[i].Equal(second.Specs[i]) {
			t.Errorf("进程 %s 两次加载结果不相等:\n%+v\n%+v", first.Specs[i].Name, first.Specs[i], second.Specs[i])
		}
	}
}
