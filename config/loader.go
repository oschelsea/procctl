package config

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigLoader YAML 配置文件加载器。
type ConfigLoader struct {
	placeholder *PlaceholderResolver
	validator   *ConfigValidator
}

// NewConfigLoader 创建配置加载器。
func NewConfigLoader() *ConfigLoader {
	return &ConfigLoader{
		placeholder: NewPlaceholderResolver(),
		validator:   NewConfigValidator(),
	}
}

// LoadFromFile 从文件加载配置。
func (l *ConfigLoader) LoadFromFile(path string) (*ControllerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("配置文件不存在: %s", path)
		}
		return nil, fmt.Errorf("加载配置文件失败: %w", err)
	}
	return l.loadConfig(string(data))
}

// LoadFromResource 从资源路径加载配置（与文件加载行为一致）。
func (l *ConfigLoader) LoadFromResource(path string) (*ControllerConfig, error) {
	return l.LoadFromFile(path)
}

func (l *ConfigLoader) loadConfig(yamlContent string) (*ControllerConfig, error) {
	// 预处理：解析所有 ${key} / ${key:default} 占位符
	processed, err := l.placeholder.Resolve(yamlContent)
	if err != nil {
		return nil, err
	}
	slog.Debug("解析后的配置:\n" + processed)

	var config ControllerConfig
	if err := yaml.Unmarshal([]byte(processed), &config); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}

	// 填充默认值
	for _, p := range config.Processes {
		if p != nil {
			p.ApplyDefaults()
		}
	}

	// 验证配置
	if err := l.validator.Validate(&config); err != nil {
		return nil, err
	}

	// 反序列化后的占位符解析（LATEST_SEMANTIC_VERSION 与 enabled 环境变量控制）
	l.resolvePostDeserialization(&config)
	return &config, nil
}

// resolvePostDeserialization 解析反序列化后仍需处理的占位符。
func (l *ConfigLoader) resolvePostDeserialization(config *ControllerConfig) {
	for _, p := range config.Processes {
		l.resolveProcessConfigPlaceholders(p)
	}
}

func (l *ConfigLoader) resolveProcessConfigPlaceholders(p *ProcessConfig) {
	if p == nil {
		return
	}

	// 处理 args 中的 LATEST_SEMANTIC_VERSION
	for i, arg := range p.Args {
		if arg != "" && strings.Contains(arg, "${"+LatestSemanticVersion) {
			if resolved, err := l.placeholder.ResolveLatestSemanticVersion(arg, p.WorkingDirectory); err == nil {
				p.Args[i] = resolved
			} else {
				slog.Warn(err.Error())
			}
		}
	}

	// 处理 shutdownArgs 中的 LATEST_SEMANTIC_VERSION
	for i, arg := range p.ShutdownArgs {
		if arg != "" && strings.Contains(arg, "${"+LatestSemanticVersion) {
			if resolved, err := l.placeholder.ResolveLatestSemanticVersion(arg, p.WorkingDirectory); err == nil {
				p.ShutdownArgs[i] = resolved
			} else {
				slog.Warn(err.Error())
			}
		}
	}

	// 通过环境变量控制进程启用状态，例如 webapp -> WEBAPP_ENABLED
	if p.Name != "" {
		envVarName := strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_")) + "_ENABLED"
		enabled := l.placeholder.resolveBoolean(envVarName, p.IsEnabled())
		p.Enabled = &enabled
		slog.Debug(fmt.Sprintf("进程 %s 的启用状态设置为: %v", p.Name, enabled))
	}
}
