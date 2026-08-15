package config

import (
	"fmt"
	"log/slog"
	"strings"
)

// ConfigValidator 配置验证器。
type ConfigValidator struct{}

// NewConfigValidator 创建配置验证器。
func NewConfigValidator() *ConfigValidator { return &ConfigValidator{} }

// Validate 验证控制器配置。返回 error 表示存在致命错误。
func (v *ConfigValidator) Validate(config *ControllerConfig) error {
	var errors []string

	if len(config.Processes) == 0 {
		errors = append(errors, "进程配置列表不能为空")
		return formatErrors(errors)
	}

	v.validateProcessConfigs(config.Processes, &errors)
	if len(errors) > 0 {
		return formatErrors(errors)
	}
	return nil
}

func formatErrors(errors []string) error {
	slog.Error("配置验证发现以下错误:")
	for _, e := range errors {
		slog.Error("  " + e)
	}
	return fmt.Errorf("配置验证失败，请检查配置文件")
}

func (v *ConfigValidator) validateProcessConfigs(processes []*ProcessConfig, errors *[]string) {
	names := map[string]bool{}

	// 第一轮：验证单个进程配置并收集所有进程名称
	for _, p := range processes {
		// YAML 中空的 "-" 条目会反序列化为 nil；loader 已提前报错，这里防御性兜底，
		// 避免直接访问字段导致 panic
		if p == nil {
			*errors = append(*errors, "存在空的进程条目")
			continue
		}
		v.validateProcessConfig(p, names, errors)
	}

	// 第二轮：验证依赖关系
	v.validateDependencies(processes, names, errors)

	// 第三轮：检测循环依赖
	v.validateDependencyCycles(processes, errors)
}

func (v *ConfigValidator) validateProcessConfig(p *ProcessConfig, names map[string]bool, errors *[]string) {
	name := p.Name
	if strings.TrimSpace(name) == "" {
		*errors = append(*errors, "进程名称不能为空")
		return
	}
	if names[name] {
		*errors = append(*errors, "进程名称重复: "+name)
	} else {
		names[name] = true
	}

	if strings.TrimSpace(p.Command) == "" {
		*errors = append(*errors, "进程 "+name+" 的命令不能为空")
	}

	if p.GetRestartInterval() < 0 {
		*errors = append(*errors, fmt.Sprintf("进程 %s 的重启间隔不能为负数", name))
	} else if p.GetRestartInterval() < 1000 {
		slog.Warn(fmt.Sprintf("进程 %s 的重启间隔过小（%dms），可能导致系统资源过度消耗", name, p.GetRestartInterval()))
	}

	if p.GetHealthCheckInterval() < 0 {
		*errors = append(*errors, fmt.Sprintf("进程 %s 的健康检查间隔不能为负数", name))
	} else if p.GetHealthCheckInterval() < 5000 {
		slog.Warn(fmt.Sprintf("进程 %s 的健康检查间隔过小（%dms），可能导致系统资源过度消耗", name, p.GetHealthCheckInterval()))
	}

	if p.GetHealthCheckTimeout() <= 0 {
		*errors = append(*errors, fmt.Sprintf("进程 %s 的健康检查超时时间必须大于0", name))
	} else if p.GetHealthCheckTimeout() > 60000 {
		slog.Warn(fmt.Sprintf("进程 %s 的健康检查超时时间过长（%dms），可能导致响应缓慢", name, p.GetHealthCheckTimeout()))
	}

	if p.HealthCheckPort > 0 {
		if p.HealthCheckPort < 1 || p.HealthCheckPort > 65535 {
			*errors = append(*errors, fmt.Sprintf("进程 %s 的健康检查端口无效: %d", name, p.HealthCheckPort))
		}
		if p.HealthCheckPath != "" && !strings.HasPrefix(p.HealthCheckPath, "/") {
			slog.Warn(fmt.Sprintf("进程 %s 的健康检查路径建议以 '/' 开头: %s", name, p.HealthCheckPath))
		}
	}

	if p.RedirectOutput {
		if strings.TrimSpace(p.StdoutFile) == "" {
			slog.Warn(fmt.Sprintf("进程 %s 启用了输出重定向但未指定标准输出文件，输出将被丢弃", name))
		}
		if !p.RedirectErrorToStdout && strings.TrimSpace(p.StderrFile) == "" {
			slog.Warn(fmt.Sprintf("进程 %s 启用了输出重定向但未指定错误输出文件，错误输出将被丢弃", name))
		}
	}
}

func (v *ConfigValidator) validateDependencies(processes []*ProcessConfig, names map[string]bool, errors *[]string) {
	for _, p := range processes {
		if strings.TrimSpace(p.Name) == "" {
			continue
		}
		for _, dep := range p.Dependencies {
			if !names[dep] {
				*errors = append(*errors, fmt.Sprintf("进程 %s 依赖的进程不存在: %s", p.Name, dep))
			}
		}
	}
}

// validateDependencyCycles 使用 DFS 检测循环依赖。
func (v *ConfigValidator) validateDependencyCycles(processes []*ProcessConfig, errors *[]string) {
	processMap := make(map[string]*ProcessConfig, len(processes))
	for _, p := range processes {
		if p != nil {
			processMap[p.Name] = p
		}
	}

	visited := map[string]bool{}
	recursionStack := map[string]bool{}

	for _, p := range processes {
		if !visited[p.Name] {
			cycle := []string{}
			if hasCycle(p.Name, processMap, visited, recursionStack, &cycle) {
				*errors = append(*errors, "检测到进程循环依赖: "+strings.Join(cycle, " -> "))
				break
			}
		}
	}
}

func hasCycle(name string, processMap map[string]*ProcessConfig, visited, recursionStack map[string]bool, cycle *[]string) bool {
	visited[name] = true
	recursionStack[name] = true
	*cycle = append(*cycle, name)

	if p, ok := processMap[name]; ok {
		for _, dep := range p.Dependencies {
			if _, exists := processMap[dep]; !exists {
				continue
			}
			if recursionStack[dep] {
				start := indexOf(*cycle, dep)
				if start >= 0 {
					c := append([]string{}, (*cycle)[start:]...)
					c = append(c, dep)
					*cycle = c
				}
				return true
			}
			if !visited[dep] {
				if hasCycle(dep, processMap, visited, recursionStack, cycle) {
					return true
				}
			}
		}
	}

	delete(recursionStack, name)
	if len(*cycle) > 0 && (*cycle)[len(*cycle)-1] == name {
		*cycle = (*cycle)[:len(*cycle)-1]
	}
	return false
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}
