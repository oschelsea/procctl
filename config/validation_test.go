package config

import (
	"math"
	"strings"
	"testing"
	"time"
)

// validSpec 返回能通过校验的最小运行时配置，各用例在此基础上改动一个字段。
func validSpec(name string) ProcessSpec {
	return ProcessSpec{
		Name:    name,
		Enabled: true,
		Exec:    ExecSpec{Command: "server"},
		Restart: RestartSpec{
			Policy: RestartOnFailure, MaxAttempts: -1, InitialDelay: time.Second, MaxDelay: time.Minute, Multiplier: 2,
		},
		Health:   HealthSpec{Type: HealthDisabled},
		Shutdown: ShutdownSpec{Timeout: time.Second},
	}
}

func withHealth(kind HealthType, address string) func(*ProcessSpec) {
	return func(p *ProcessSpec) {
		p.Health = HealthSpec{Type: kind, Address: address, Interval: time.Second, Timeout: time.Second, FailureThreshold: 1}
	}
}

func chain(steps ...func(*ProcessSpec)) func(*ProcessSpec) {
	return func(p *ProcessSpec) {
		for _, step := range steps {
			step(p)
		}
	}
}

// 每条校验规则都要拒绝越界值，并在错误信息里点名是哪个进程、哪类配置。
func TestValidateSpecsRejectsEachInvalidField(t *testing.T) {
	tcp := withHealth(HealthTCP, "127.0.0.1:80")
	http := withHealth(HealthHTTP, "127.0.0.1:80")
	cases := []struct {
		name   string
		mutate func(*ProcessSpec)
		want   string
	}{
		{"blank name", func(p *ProcessSpec) { p.Name = "  " }, "进程名称不能为空"},
		{"blank command", func(p *ProcessSpec) { p.Exec.Command = " \t" }, "命令不能为空"},
		{"empty restart policy", func(p *ProcessSpec) { p.Restart.Policy = "" }, "重启策略无效"},
		{"restart policy is case sensitive", func(p *ProcessSpec) { p.Restart.Policy = "Always" }, "重启策略无效"},
		{"zero initial delay", func(p *ProcessSpec) { p.Restart.InitialDelay = 0 }, "退避配置无效"},
		{"zero max delay", func(p *ProcessSpec) { p.Restart.MaxDelay = 0 }, "退避配置无效"},
		{"initial delay above max", func(p *ProcessSpec) { p.Restart.InitialDelay = 2 * time.Minute }, "退避配置无效"},
		{"negative reset", func(p *ProcessSpec) { p.Restart.ResetAfter = -1 }, "退避配置无效"},
		{"multiplier below one", func(p *ProcessSpec) { p.Restart.Multiplier = 0.99 }, "退避配置无效"},
		{"multiplier NaN", func(p *ProcessSpec) { p.Restart.Multiplier = math.NaN() }, "退避配置无效"},
		{"multiplier Inf", func(p *ProcessSpec) { p.Restart.Multiplier = math.Inf(1) }, "退避配置无效"},
		{"negative jitter", func(p *ProcessSpec) { p.Restart.Jitter = -0.01 }, "退避配置无效"},
		{"jitter of one", func(p *ProcessSpec) { p.Restart.Jitter = 1 }, "退避配置无效"},
		{"jitter NaN", func(p *ProcessSpec) { p.Restart.Jitter = math.NaN() }, "退避配置无效"},
		{"max attempts below -1", func(p *ProcessSpec) { p.Restart.MaxAttempts = -2 }, "最大重启次数"},
		{"unknown health type", withHealth("grpc", "127.0.0.1:80"), "健康检查类型无效"},
		{"zero interval", chain(tcp, func(p *ProcessSpec) { p.Health.Interval = 0 }), "健康检查配置无效"},
		{"zero timeout", chain(tcp, func(p *ProcessSpec) { p.Health.Timeout = 0 }), "健康检查配置无效"},
		{"negative initial delay", chain(tcp, func(p *ProcessSpec) { p.Health.InitialDelay = -1 }), "健康检查配置无效"},
		{"zero failure threshold", chain(tcp, func(p *ProcessSpec) { p.Health.FailureThreshold = 0 }), "健康检查配置无效"},
		{"negative start period", chain(tcp, func(p *ProcessSpec) { p.Health.StartPeriod = -1 }), "startPeriod"},
		{"address without port", withHealth(HealthTCP, "127.0.0.1"), "健康检查地址无效"},
		{"empty address", withHealth(HealthTCP, ""), "健康检查地址无效"},
		{"non-numeric port", withHealth(HealthTCP, "127.0.0.1:http"), "端口无效"},
		{"port zero", withHealth(HealthTCP, "127.0.0.1:0"), "端口无效"},
		{"port above range", withHealth(HealthTCP, "127.0.0.1:65536"), "端口无效"},
		{"http without host", withHealth(HealthHTTP, ":80"), "缺少主机名"},
		{"http path with newline", chain(http, func(p *ProcessSpec) { p.Health.Path = "/a\r\nX: 1" }), "非法换行符"},
		{"zero shutdown timeout", func(p *ProcessSpec) { p.Shutdown.Timeout = 0 }, "关闭超时时间"},
		{"negative max size", func(p *ProcessSpec) { p.Output.MaxSize = -1 }, "output.maxSize"},
		{"archiving without backups", func(p *ProcessSpec) { p.Output.MaxSize = 1 }, "output.maxBackups"},
		{"blank cleanup keyword", func(p *ProcessSpec) { p.Cleanup.CommandLineKeywords = []string{"ok", " "} }, "清理关键字"},
		{"unknown dependency", func(p *ProcessSpec) { p.Dependencies = []string{"ghost"} }, "依赖的进程不存在: ghost"},
		{"self dependency", func(p *ProcessSpec) { p.Dependencies = []string{"api"} }, "不能依赖自身"},
		{"duplicate dependency", func(p *ProcessSpec) { p.Dependencies = []string{"db", "db"} }, "重复依赖: db"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := validSpec("api")
			tc.mutate(&spec)
			err := ValidateSpecs([]ProcessSpec{spec, validSpec("db")})
			if err == nil {
				t.Fatalf("invalid spec was accepted: %+v", spec)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q should mention %q", err, tc.want)
			}
			if spec.Name == "api" && !strings.Contains(err.Error(), "api") {
				t.Fatalf("error %q does not name the offending process", err)
			}
		})
	}
}

// 边界上的合法取值不能被误拒。
func TestValidateSpecsAcceptsBoundaryValues(t *testing.T) {
	cases := map[string]func(*ProcessSpec){
		"minimal":                    func(*ProcessSpec) {},
		"no restarts":                func(p *ProcessSpec) { p.Restart.MaxAttempts = 0 },
		"constant backoff":           func(p *ProcessSpec) { p.Restart.Multiplier = 1 },
		"equal initial and max":      func(p *ProcessSpec) { p.Restart.InitialDelay = p.Restart.MaxDelay },
		"jitter just below one":      func(p *ProcessSpec) { p.Restart.Jitter = 0.999 },
		"never reset":                func(p *ProcessSpec) { p.Restart.ResetAfter = 0 },
		"lowest port":                withHealth(HealthTCP, "127.0.0.1:1"),
		"highest port":               withHealth(HealthTCP, "127.0.0.1:65535"),
		"tcp on all interfaces":      withHealth(HealthTCP, ":80"),
		"http over IPv6":             withHealth(HealthHTTP, "[::1]:80"),
		"no archiving, no backups":   func(p *ProcessSpec) { p.Output.MaxBackups = 0 },
		"archiving with one backup":  func(p *ProcessSpec) { p.Output.MaxSize, p.Output.MaxBackups = 1, 1 },
		"health ignored if disabled": func(p *ProcessSpec) { p.Health = HealthSpec{Type: HealthDisabled, Address: "bogus"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			spec := validSpec("api")
			mutate(&spec)
			if err := ValidateSpecs([]ProcessSpec{spec}); err != nil {
				t.Fatalf("valid spec was rejected: %v", err)
			}
		})
	}
}

func TestValidateSpecsRejectsEmptyListAndDuplicateNames(t *testing.T) {
	if err := ValidateSpecs(nil); err == nil {
		t.Fatal("an empty process list must be rejected")
	}
	err := ValidateSpecs([]ProcessSpec{validSpec("api"), validSpec("api")})
	if err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("duplicate names: %v", err)
	}
}

// 循环依赖的错误信息要给出完整的环，且不混入环外的进程。
func TestDependencyCycleReportsPath(t *testing.T) {
	entry, a, b, c := validSpec("entry"), validSpec("a"), validSpec("b"), validSpec("c")
	entry.Dependencies = []string{"a"}
	a.Dependencies = []string{"b"}
	b.Dependencies = []string{"c"}
	c.Dependencies = []string{"a"}
	err := ValidateSpecs([]ProcessSpec{entry, a, b, c})
	if err == nil || !strings.Contains(err.Error(), "a -> b -> c -> a") {
		t.Fatalf("cycle error = %v, want the full path a -> b -> c -> a", err)
	}
	if strings.Contains(err.Error(), "entry") {
		t.Fatalf("process outside the cycle is blamed: %v", err)
	}

	// 菱形依赖共享下游，但没有环。
	c.Dependencies = nil
	entry.Dependencies = []string{"a", "b"}
	if err := ValidateSpecs([]ProcessSpec{entry, a, b, c}); err != nil {
		t.Fatalf("a diamond is not a cycle: %v", err)
	}
}

// Clone 是运行期所有权边界：改动副本的任何集合都不能影响原配置。
func TestCloneDoesNotShareCollections(t *testing.T) {
	original := fullyPopulatedSpec()
	clone := original.Clone()
	clone.Dependencies[0] = "changed"
	clone.Exec.Args[0] = "changed"
	clone.Exec.Environment["MODE"] = "changed"
	clone.Shutdown.Args[0] = "changed"
	clone.Cleanup.CommandLineKeywords[0] = "changed"
	if !original.Equal(fullyPopulatedSpec()) {
		t.Fatalf("mutating the clone changed the original: %+v", original)
	}
	if empty := (ProcessSpec{}).Clone(); empty.Exec.Environment != nil || empty.Dependencies != nil {
		t.Fatalf("cloning nil collections should keep them nil: %+v", empty)
	}
}
