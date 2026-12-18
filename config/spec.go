package config

import (
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"
)

const CurrentVersion = 2

type RestartPolicy string

const (
	RestartNever     RestartPolicy = "never"
	RestartOnFailure RestartPolicy = "on-failure"
	RestartAlways    RestartPolicy = "always"
)

type HealthType string

const (
	HealthDisabled HealthType = "disabled"
	HealthTCP      HealthType = "tcp"
	HealthHTTP     HealthType = "http"
)

// ProcessSpec 是运行期只读配置。构造完成后不得修改其字段或集合。
type ProcessSpec struct {
	Name         string
	DisplayName  string
	Enabled      bool
	Priority     int
	AutoStart    bool
	Dependencies []string
	Exec         ExecSpec
	Restart      RestartSpec
	Health       HealthSpec
	Shutdown     ShutdownSpec
	Output       OutputSpec
	Cleanup      CleanupSpec
}

type ExecSpec struct {
	Command        string
	Args           []string
	WorkingDir     string
	Environment    map[string]string
	VisibleConsole bool
}

type RestartSpec struct {
	Policy       RestartPolicy
	MaxAttempts  int
	InitialDelay time.Duration
	MaxDelay     time.Duration
	Multiplier   float64
	Jitter       float64
	ResetAfter   time.Duration
}

type HealthSpec struct {
	Type             HealthType
	Address          string
	Path             string
	InitialDelay     time.Duration
	Interval         time.Duration
	Timeout          time.Duration
	FailureThreshold int
}

type ShutdownSpec struct {
	Command string
	Args    []string
	Timeout time.Duration
}

type OutputSpec struct {
	Redirect              bool
	StdoutFile            string
	StderrFile            string
	RedirectErrorToStdout bool
}

type CleanupSpec struct {
	CommandLineKeywords []string
	ByPort              bool
}

// ControllerConfig 控制器配置。
type ControllerConfig struct {
	// Version 是配置文件声明的版本号。
	Version int
	// Specs 是完成默认值、路径解析和严格验证后的不可变运行时配置。
	Specs []ProcessSpec
}

// Clone 返回与原配置不共享可变集合的副本，用于建立运行期所有权边界。
func (p ProcessSpec) Clone() ProcessSpec {
	p.Dependencies = append([]string(nil), p.Dependencies...)
	p.Exec.Args = append([]string(nil), p.Exec.Args...)
	p.Exec.Environment = cloneStringsMap(p.Exec.Environment)
	p.Shutdown.Args = append([]string(nil), p.Shutdown.Args...)
	p.Cleanup.CommandLineKeywords = append([]string(nil), p.Cleanup.CommandLineKeywords...)
	return p
}

func cloneStringsMap(input map[string]string) map[string]string {
	if input == nil {
		return nil
	}
	result := make(map[string]string, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}

func validateSpecs(specs []ProcessSpec) error {
	if len(specs) == 0 {
		return fmt.Errorf("进程配置列表不能为空")
	}
	byName := make(map[string]ProcessSpec, len(specs))
	for _, p := range specs {
		if strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("进程名称不能为空")
		}
		if _, exists := byName[p.Name]; exists {
			return fmt.Errorf("进程名称重复: %s", p.Name)
		}
		if strings.TrimSpace(p.Exec.Command) == "" {
			return fmt.Errorf("进程 %s 的命令不能为空", p.Name)
		}
		switch p.Restart.Policy {
		case RestartNever, RestartOnFailure, RestartAlways:
		default:
			return fmt.Errorf("进程 %s 的重启策略无效: %s", p.Name, p.Restart.Policy)
		}
		if p.Restart.InitialDelay <= 0 || p.Restart.MaxDelay <= 0 || p.Restart.InitialDelay > p.Restart.MaxDelay || p.Restart.ResetAfter < 0 ||
			p.Restart.Multiplier < 1 || math.IsNaN(p.Restart.Multiplier) || math.IsInf(p.Restart.Multiplier, 0) ||
			p.Restart.Jitter < 0 || p.Restart.Jitter >= 1 || math.IsNaN(p.Restart.Jitter) || math.IsInf(p.Restart.Jitter, 0) {
			return fmt.Errorf("进程 %s 的重启退避配置无效", p.Name)
		}
		if p.Restart.MaxAttempts < -1 {
			return fmt.Errorf("进程 %s 的最大重启次数不能小于 -1", p.Name)
		}
		switch p.Health.Type {
		case HealthDisabled:
		case HealthTCP, HealthHTTP:
			if p.Health.Interval <= 0 || p.Health.Timeout <= 0 || p.Health.InitialDelay < 0 || p.Health.FailureThreshold <= 0 {
				return fmt.Errorf("进程 %s 的健康检查配置无效", p.Name)
			}
			host, portText, err := net.SplitHostPort(p.Health.Address)
			if err != nil {
				return fmt.Errorf("进程 %s 的健康检查地址无效: %w", p.Name, err)
			}
			if p.Health.Type == HealthHTTP && strings.TrimSpace(host) == "" {
				return fmt.Errorf("进程 %s 的 HTTP 健康检查地址缺少主机名: %s", p.Name, p.Health.Address)
			}
			port, err := strconv.Atoi(portText)
			if err != nil || port <= 0 || port > 65535 {
				return fmt.Errorf("进程 %s 的健康检查端口无效: %s", p.Name, portText)
			}
			if p.Health.Type == HealthHTTP && strings.ContainsAny(p.Health.Path, "\r\n") {
				return fmt.Errorf("进程 %s 的 HTTP 健康检查路径包含非法换行符", p.Name)
			}
		default:
			return fmt.Errorf("进程 %s 的健康检查类型无效: %s", p.Name, p.Health.Type)
		}
		if p.Shutdown.Timeout <= 0 {
			return fmt.Errorf("进程 %s 的关闭超时时间必须大于 0", p.Name)
		}
		for _, kw := range p.Cleanup.CommandLineKeywords {
			if strings.TrimSpace(kw) == "" {
				return fmt.Errorf("进程 %s 的清理关键字不能为空白", p.Name)
			}
		}
		byName[p.Name] = p
	}
	for _, p := range specs {
		seenDependencies := make(map[string]struct{}, len(p.Dependencies))
		for _, dep := range p.Dependencies {
			if _, ok := byName[dep]; !ok {
				return fmt.Errorf("进程 %s 依赖的进程不存在: %s", p.Name, dep)
			}
			if dep == p.Name {
				return fmt.Errorf("进程 %s 不能依赖自身", p.Name)
			}
			if _, exists := seenDependencies[dep]; exists {
				return fmt.Errorf("进程 %s 重复依赖: %s", p.Name, dep)
			}
			seenDependencies[dep] = struct{}{}
		}
	}
	if cycle := dependencyCycle(specs); len(cycle) > 0 {
		return fmt.Errorf("检测到进程循环依赖: %s", strings.Join(cycle, " -> "))
	}
	return nil
}

// ValidateSpecs 校验调用方直接构造的运行时配置。
func ValidateSpecs(specs []ProcessSpec) error { return validateSpecs(specs) }

func dependencyCycle(specs []ProcessSpec) []string {
	deps := make(map[string][]string, len(specs))
	names := make([]string, 0, len(specs))
	for _, p := range specs {
		deps[p.Name] = p.Dependencies
		names = append(names, p.Name)
	}
	sort.Strings(names)
	state := map[string]uint8{}
	stack := []string{}
	var visit func(string) []string
	visit = func(name string) []string {
		state[name] = 1
		stack = append(stack, name)
		for _, dep := range deps[name] {
			if state[dep] == 0 {
				if cycle := visit(dep); len(cycle) > 0 {
					return cycle
				}
			} else if state[dep] == 1 {
				for i, item := range stack {
					if item == dep {
						return append(append([]string(nil), stack[i:]...), dep)
					}
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[name] = 2
		return nil
	}
	for _, name := range names {
		if state[name] == 0 {
			if cycle := visit(name); len(cycle) > 0 {
				return cycle
			}
		}
	}
	return nil
}
