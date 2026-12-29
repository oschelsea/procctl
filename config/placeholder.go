package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// LatestSemanticVersion 是内置的“最新语义版本号”占位符名。
const LatestSemanticVersion = "LATEST_SEMANTIC_VERSION"

var (
	// ${key} 或 ${key:default}
	placeholderPattern = regexp.MustCompile(`\$\{([^}:]+)(?::([^}]*))?\}`)
	// 精确匹配由 prefix 与 suffix 包裹的语义版本号，避免误匹配前缀中含有的数字或后缀（如 -beta）
	semverExactPattern = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)(?:\.(\d+))?$`)
	// ${LATEST_SEMANTIC_VERSION}
	latestVersionPattern = regexp.MustCompile(`\$\{` + LatestSemanticVersion + `\}`)
	// 匹配文件名或目录名模式中的前缀与后缀（允许空前缀，如 ${LATEST_SEMANTIC_VERSION}.jar）
	latestFilePattern = regexp.MustCompile(`^(.*)\$\{` + LatestSemanticVersion + `\}(.*)$`)
)

// PlaceholderResolver 占位符解析器，从环境变量与内置变量中取值。
type PlaceholderResolver struct {
	builtin map[string]string
}

// NewPlaceholderResolver 创建占位符解析器。
func NewPlaceholderResolver() *PlaceholderResolver {
	r := &PlaceholderResolver{builtin: map[string]string{}}
	if wd, err := os.Getwd(); err == nil {
		r.builtin["user.dir"] = wd
	}
	if home, err := os.UserHomeDir(); err == nil {
		r.builtin["user.home"] = home
	}
	r.builtin["file.separator"] = string(os.PathSeparator)
	r.builtin["path.separator"] = string(os.PathListSeparator)
	return r
}

// resolveValue 按优先级解析单个占位符：环境变量 -> 内置变量 -> 默认值。
// hasDefault 表示占位符是否声明了默认值（区分 ${KEY} 与 ${KEY:}，后者默认值为空字符串）。
func (r *PlaceholderResolver) resolveValue(key string, defaultValue string, hasDefault bool) (string, error) {
	if v, ok := os.LookupEnv(key); ok {
		return v, nil
	}
	if v, ok := r.builtin[key]; ok {
		return v, nil
	}
	if hasDefault {
		return defaultValue, nil
	}
	if key == LatestSemanticVersion {
		return "${" + key + "}", nil
	}
	return "", fmt.Errorf("无法解析占位符: %s", key)
}

// Resolve 解析文本中所有 ${key} 或 ${key:default} 占位符。
func (r *PlaceholderResolver) Resolve(text string) (string, error) {
	if text == "" {
		return text, nil
	}
	var firstErr error
	result := placeholderPattern.ReplaceAllStringFunc(text, func(m string) string {
		sub := placeholderPattern.FindStringSubmatch(m)
		if sub == nil {
			return m
		}
		// sub[1]=key, sub[2]=冒号后的默认值（可能为空字符串）
		// 通过原始匹配中是否包含 ':' 来判断是否声明了默认值
		hasDefault := strings.Contains(m[2:len(m)-1], ":")
		if strings.Contains(sub[2], "${") {
			// 默认值到第一个 } 为止，嵌套写法会悄悄得到残缺的结果（多出一个 }，或保留内层的原文）。
			if firstErr == nil {
				firstErr = fmt.Errorf("占位符 %s 的默认值中不能再使用占位符: %s", sub[1], text)
			}
			return m
		}
		val, err := r.resolveValue(sub[1], sub[2], hasDefault)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return m
		}
		return val
	})
	return result, firstErr
}

// ResolveLatestSemanticVersion 解析文本中的 ${LATEST_SEMANTIC_VERSION} 占位符，
// 在工作目录下查找匹配的最大版本号文件。
func (r *PlaceholderResolver) ResolveLatestSemanticVersion(text, workingDirectory string) (string, error) {
	return r.resolveLatestSemanticVersion(text, workingDirectory, false)
}

// ResolveLatestSemanticVersionDir 解析目录路径中的 ${LATEST_SEMANTIC_VERSION} 占位符，
// 在基准目录下查找匹配的最大版本号子目录。
func (r *PlaceholderResolver) ResolveLatestSemanticVersionDir(text, baseDirectory string) (string, error) {
	return r.resolveLatestSemanticVersion(text, baseDirectory, true)
}

func (r *PlaceholderResolver) resolveLatestSemanticVersion(text, workingDirectory string, matchDirs bool) (string, error) {
	if !latestVersionPattern.MatchString(text) {
		return text, nil
	}
	latest, err := r.findLatestVersionFromPath(text, workingDirectory, matchDirs)
	if err != nil {
		return "", err
	}
	if latest == "" {
		latest = latestVersionPattern.FindString(text)
	}
	return latestVersionPattern.ReplaceAllString(text, latest), nil
}

// findLatestVersionFromPath 基于文件路径或目录路径模式查找最新版本号。
func (r *PlaceholderResolver) findLatestVersionFromPath(filePathPattern, workingDirectory string, matchDirs bool) (string, error) {
	normalized := filepath.FromSlash(filePathPattern)

	directory := ""
	fileNamePattern := normalized
	if i := strings.LastIndexAny(normalized, "/\\"); i >= 0 {
		directory = normalized[:i]
		// 保留磁盘根目录或 POSIX 根目录（如 "/" 或 "C:\"）
		if directory == "" && strings.HasPrefix(normalized, string(os.PathSeparator)) {
			directory = string(os.PathSeparator)
		} else if len(directory) == 2 && directory[1] == ':' && i+1 < len(normalized) {
			directory = normalized[:i+1]
		}
		fileNamePattern = normalized[i+1:]
	}

	// 从文件名模式中提取前缀和后缀（允许空前缀）
	fileMatch := latestFilePattern.FindStringSubmatch(fileNamePattern)
	if fileMatch == nil {
		return "", fmt.Errorf("无法解析文件名模式: %s", fileNamePattern)
	}
	prefix, suffix := fileMatch[1], fileMatch[2]

	searchDir := directory
	if directory == "" {
		// 仅文件名，使用工作目录
		searchDir = workingDirectory
	} else if !filepath.IsAbs(directory) && workingDirectory != "" {
		searchDir = filepath.Join(workingDirectory, directory)
	}

	latest := r.findLatestSemanticVersion(searchDir, prefix, suffix, matchDirs)
	if latest == "" {
		return "", fmt.Errorf("在目录 %s 中找不到匹配 %s*%s 的条目", searchDir, prefix, suffix)
	}
	return latest, nil
}

// findLatestSemanticVersion 在指定目录中查找匹配前缀/后缀的最新语义版本号。
func (r *PlaceholderResolver) findLatestSemanticVersion(directory, prefix, suffix string, matchDirs bool) string {
	if strings.TrimSpace(directory) == "" {
		return ""
	}
	st, err := os.Stat(directory)
	if err != nil || !st.IsDir() {
		return ""
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return ""
	}

	versions := make([]semanticVersion, 0)
	for _, e := range entries {
		name := e.Name()
		if len(name) < len(prefix)+len(suffix) {
			continue
		}
		if prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		if suffix != "" && !strings.HasSuffix(name, suffix) {
			continue
		}
		middle := name[len(prefix) : len(name)-len(suffix)]
		if v, err := parseSemanticVersion(middle); err == nil && entryMatches(directory, e, matchDirs) {
			versions = append(versions, v)
		}
	}
	if len(versions) == 0 {
		return ""
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].less(versions[j]) })
	return versions[len(versions)-1].String()
}

// entryMatches 判断目录项是否为所要的种类（目录或文件）。符号链接和目录联接按它指向的目标判断：
// 用链接切换版本很常见，忽略它们会悄悄选中旧版本。目标已不存在的链接两者都不是。
func entryMatches(directory string, entry os.DirEntry, wantDir bool) bool {
	if entry.IsDir() || entry.Type().IsRegular() {
		return entry.IsDir() == wantDir
	}
	info, err := os.Stat(filepath.Join(directory, entry.Name()))
	return err == nil && info.IsDir() == wantDir
}

// semanticVersion 语义版本号，支持三段式与四段式。
type semanticVersion struct {
	// text 是文件名中的原文。解析结果要拼回真实存在的文件名，因此不能由数值重新格式化：
	// 按日期编号的 2024.01.15 会丢掉前导零。
	text string
	// parts 是去掉前导零的各段数字。以文本保存，段长不受整数范围限制（如 20240115103000123456）。
	parts []string
}

func parseSemanticVersion(s string) (semanticVersion, error) {
	m := semverExactPattern.FindStringSubmatch(s)
	if m == nil {
		return semanticVersion{}, fmt.Errorf("无效的语义版本格式: %s", s)
	}
	v := semanticVersion{text: s}
	for _, part := range m[1:] {
		if part == "" {
			continue // 三段式没有第四段
		}
		v.parts = append(v.parts, strings.TrimLeft(part, "0"))
	}
	return v, nil
}

func (v semanticVersion) less(o semanticVersion) bool {
	for i := 0; i < len(v.parts) && i < len(o.parts); i++ {
		if c := compareDigits(v.parts[i], o.parts[i]); c != 0 {
			return c < 0
		}
	}
	// 前三段相同：四段式大于三段式（1.2.3 < 1.2.3.0）。
	if len(v.parts) != len(o.parts) {
		return len(v.parts) < len(o.parts)
	}
	// 数值相等、写法不同（1.2.3 与 1.02.3）：按原文排序，使选择结果固定。
	return v.text < o.text
}

// compareDigits 比较两个不含前导零的非负整数文本。
func compareDigits(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(a, b)
}

func (v semanticVersion) String() string { return v.text }

// resolveBoolean 解析布尔类型的环境变量。
func (r *PlaceholderResolver) resolveBoolean(key string, defaultValue bool) bool {
	v, err := r.resolveValue(key, strconv.FormatBool(defaultValue), true)
	if err != nil {
		return defaultValue
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return defaultValue
	}
	return b
}
