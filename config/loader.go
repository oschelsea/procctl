package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigLoader YAML 配置文件加载器。
type ConfigLoader struct {
	placeholder *PlaceholderResolver
	// blank 是由占位符解析得到的空值节点（空串、null、~），供引用它们的别名使用，见 resolveNodePlaceholders。
	blank map[*yaml.Node]bool
}

// NewConfigLoader 创建配置加载器。
func NewConfigLoader() *ConfigLoader {
	return &ConfigLoader{
		placeholder: NewPlaceholderResolver(),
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
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("解析配置文件路径失败: %w", err)
	}
	return l.loadConfigAt(string(data), filepath.Dir(abs))
}

func (l *ConfigLoader) loadConfigAt(yamlContent, baseDir string) (*ControllerConfig, error) {
	// 先解析为节点树，在节点树上解析 ${key} / ${key:default} 占位符，
	// 避免误解析 YAML 注释中的 ${...}，同时保留数值等类型的隐式转换。
	var root yaml.Node
	decoder := yaml.NewDecoder(strings.NewReader(yamlContent))
	if err := decoder.Decode(&root); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) == 0 {
		return nil, fmt.Errorf("配置文件为空")
	}
	if err := rejectExtraDocuments(decoder); err != nil {
		return nil, err
	}
	l.blank = map[*yaml.Node]bool{}
	if err := l.resolveNodePlaceholders(root.Content[0]); err != nil {
		return nil, err
	}
	if err := checkVersion(root.Content[0]); err != nil {
		return nil, err
	}
	return l.decodeFile(root.Content[0], baseDir)
}

// rejectExtraDocuments 拒绝第一个文档之后还有内容的文件：只有第一个文档会生效，
// 写在 "---" 之后的进程若被静默忽略，用户会以为它们已在管理之中。末尾多出的空文档不影响。
func rejectExtraDocuments(decoder *yaml.Decoder) error {
	for {
		var extra yaml.Node
		if err := decoder.Decode(&extra); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("解析配置文件失败: %w", err)
		}
		if len(extra.Content) > 0 && extra.Content[0].ShortTag() != "!!null" {
			return fmt.Errorf("配置文件只能包含一个 YAML 文档：第 %d 行起的内容位于 \"---\" 之后，不会生效", extra.Content[0].Line)
		}
	}
}

// checkVersion 在严格解码之前检查 version，使旧格式的配置得到明确的提示，而不是一长串未知字段。
func checkVersion(root *yaml.Node) error {
	if root.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(root.Content); i += 2 {
			value := root.Content[i+1]
			if root.Content[i].Value != "version" || value.ShortTag() == "!!null" {
				continue
			}
			var version yamlInt
			if err := value.Decode(&version); err != nil {
				return fmt.Errorf("第 %d 行的 version 无效：应为整数 %d（不加引号）", value.Line, CurrentVersion)
			}
			if version != CurrentVersion {
				return fmt.Errorf("不支持的配置版本: %d", version)
			}
			return nil
		}
	}
	return fmt.Errorf("配置文件缺少 version 字段：旧版扁平格式已不再支持，请声明 version: %d", CurrentVersion)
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
			// （例如 address 中的端口占位符解析为数字后仍应按字符串处理）；
			// 带引号的标量保持字符串语义不变。
			if node.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle|yaml.TaggedStyle) == 0 {
				node.Tag = ""
			}
			if resolved == "" || node.ShortTag() == "!!null" {
				l.blank[node] = true
			}
		}
	case yaml.MappingNode, yaml.SequenceNode:
		for i, child := range node.Content {
			if err := l.resolveNodePlaceholders(child); err != nil {
				return err
			}
			// 别名可能引用别处的占位符，而同一个空值在列表和映射中含义不同，因此替换引用处的节点，不改动原节点。
			target := child
			if child.Kind == yaml.AliasNode {
				target = child.Alias
			}
			if !l.blank[target] {
				continue
			}
			replacement := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: target.Value, Line: child.Line, Column: child.Column}
			switch {
			case node.Kind == yaml.SequenceNode:
				// 列表中的占位符解析为空串（或 null、~）时仍是一个元素：解码器会丢弃列表里的空值，
				// 使后面的参数整体前移。直接写在列表里的空值不是占位符，解码时报错（见 unknownFieldChecker）。
			case i%2 == 1 && target.Value == "":
				// 映射的值解析为空表示“未配置”，取默认值；带不带引号都一样，
				// 否则 timeout: "${TIMEOUT:}" 会因为空串不是有效时长而使整份配置无法加载。
				replacement.Tag = "!!null"
			default:
				continue
			}
			node.Content[i] = replacement
		}
	}
	// 别名节点指向的目标节点会在其锚点位置被解析，无需重复处理
	return nil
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

// resolveLatestDirIn 解析目录路径中的 ${LATEST_SEMANTIC_VERSION} 占位符；
// 在基准目录中匹配最大版本号子目录。
func (l *ConfigLoader) resolveLatestDirIn(text, baseDirectory string) string {
	if text == "" || !strings.Contains(text, "${"+LatestSemanticVersion) {
		return text
	}
	resolved, err := l.placeholder.ResolveLatestSemanticVersionDir(text, baseDirectory)
	if err != nil {
		slog.Warn(err.Error())
		return text
	}
	return resolved
}
