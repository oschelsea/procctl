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

func (l *ConfigLoader) loadConfig(yamlContent string) (*ControllerConfig, error) {
	// 先解析为节点树，在节点树上解析 ${key} / ${key:default} 占位符，
	// 避免误解析 YAML 注释中的 ${...}，同时保留数值等类型的隐式转换。
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(yamlContent), &root); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, fmt.Errorf("配置文件为空")
	}
	if err := l.resolveNodePlaceholders(root.Content[0]); err != nil {
		return nil, err
	}

	var config ControllerConfig
	if err := root.Decode(&config); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}

	// 空进程条目（processes 列表下的空 "-" 项）会反序列化为 nil，需要提前给出友好错误
	for i, p := range config.Processes {
		if p == nil {
			return nil, fmt.Errorf("配置文件中存在空的进程条目（processes 第 %d 项），请检查 YAML 格式", i+1)
		}
	}

	// 填充默认值
	for _, p := range config.Processes {
		p.ApplyDefaults()
	}

	// 验证配置
	if err := l.validator.Validate(&config); err != nil {
		return nil, err
	}

	// 反序列化后的占位符解析（LATEST_SEMANTIC_VERSION 与 enabled 环境变量控制）
	l.resolvePostDeserialization(&config)
	slog.Debug(fmt.Sprintf("配置加载完成，进程数量: %d", len(config.Processes)))
	return &config, nil
}

// resolveNodePlaceholders 递归解析节点树中标量节点的占位符（含 map 的键与值）。
func (l *ConfigLoader) resolveNodePlaceholders(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	switch node.Kind {
	case yaml.ScalarNode:
		if strings.Contains(node.Value, "${") {
			resolved, err := l.placeholder.Resolve(node.Value)
			if err != nil {
				return err
			}
			node.Value = resolved
			// 未加引号的裸量词：清空标签，让解码器按解析结果重新推断类型
			// （例如 healthCheckPort: ${MY_PORT} 解析为 9090 后应作为整数）；
			// 带引号的标量保持字符串语义不变。
			if node.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle|yaml.TaggedStyle) == 0 {
				node.Tag = ""
			}
		}
	case yaml.MappingNode, yaml.SequenceNode:
		for _, child := range node.Content {
			if err := l.resolveNodePlaceholders(child); err != nil {
				return err
			}
		}
	}
	// 别名节点指向的目标节点会在其锚点位置被解析，无需重复处理
	return nil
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

	// 工作目录本身可能含占位符，先解析，供后续版本号查找使用
	p.WorkingDirectory = l.resolveLatestIn(p.WorkingDirectory, p.WorkingDirectoryFile())
	workDir := p.WorkingDirectoryFile()

	p.Command = l.resolveLatestIn(p.Command, workDir)
	p.ShutdownCommand = l.resolveLatestIn(p.ShutdownCommand, workDir)
	p.StdoutFile = l.resolveLatestIn(p.StdoutFile, workDir)
	p.StderrFile = l.resolveLatestIn(p.StderrFile, workDir)
	for i, arg := range p.Args {
		p.Args[i] = l.resolveLatestIn(arg, workDir)
	}
	for i, arg := range p.ShutdownArgs {
		p.ShutdownArgs[i] = l.resolveLatestIn(arg, workDir)
	}
	for k, v := range p.Environment {
		p.Environment[k] = l.resolveLatestIn(v, workDir)
	}

	// 通过环境变量控制进程启用状态，例如 webapp -> WEBAPP_ENABLED
	if p.Name != "" {
		envVarName := strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_")) + "_ENABLED"
		enabled := l.placeholder.resolveBoolean(envVarName, p.IsEnabled())
		p.Enabled = &enabled
		slog.Debug(fmt.Sprintf("进程 %s 的启用状态设置为: %v", p.Name, enabled))
	}
}

// resolveLatestIn 解析文本中的 ${LATEST_SEMANTIC_VERSION} 占位符；
// 不含该占位符时原样返回，解析失败时记录警告并保留原文。
func (l *ConfigLoader) resolveLatestIn(text, workingDirectory string) string {
	if text == "" || !strings.Contains(text, "${"+LatestSemanticVersion) {
		return text
	}
	resolved, err := l.placeholder.ResolveLatestSemanticVersion(text, workingDirectory)
	if err != nil {
		slog.Warn(err.Error())
		return text
	}
	return resolved
}
