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
	// semver 版本号模式，支持可选的第四位修订号
	semverPattern = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)(?:\.(\d+))?`)
	// ${LATEST_SEMANTIC_VERSION}
	latestVersionPattern = regexp.MustCompile(`\$\{` + LatestSemanticVersion + `\}`)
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
	if !latestVersionPattern.MatchString(text) {
		return text, nil
	}
	latest, err := r.findLatestVersionFromPath(text, workingDirectory)
	if err != nil {
		return "", err
	}
	if latest == "" {
		latest = latestVersionPattern.FindString(text)
	}
	return latestVersionPattern.ReplaceAllString(text, latest), nil
}

// findLatestVersionFromPath 基于文件路径模式查找最新版本号。
func (r *PlaceholderResolver) findLatestVersionFromPath(filePathPattern, workingDirectory string) (string, error) {
	normalized := filepath.FromSlash(filePathPattern)

	directory := ""
	fileNamePattern := normalized
	if i := strings.LastIndexAny(normalized, "/\\"); i >= 0 {
		directory = normalized[:i]
		fileNamePattern = normalized[i+1:]
	}

	// 从文件名模式中提取前缀和后缀
	fileRe := regexp.MustCompile(`^(.+)\$\{` + LatestSemanticVersion + `\}(.*)$`)
	fileMatch := fileRe.FindStringSubmatch(fileNamePattern)
	if fileMatch == nil {
		return "", fmt.Errorf("无法解析文件名模式: %s", fileNamePattern)
	}
	prefix, suffix := fileMatch[1], fileMatch[2]

	searchDir := directory
	if directory == "" {
		// 仅文件名，使用工作目录
		searchDir = workingDirectory
	} else if workingDirectory != "" {
		searchDir = filepath.Join(workingDirectory, directory)
	}

	latest := r.findLatestSemanticVersion(searchDir, prefix, suffix)
	if latest == "" {
		return "", fmt.Errorf("在目录 %s 中找不到匹配 %s*%s 的文件", searchDir, prefix, suffix)
	}
	return latest, nil
}

// findLatestSemanticVersion 在指定目录中查找匹配前缀/后缀的最新语义版本号。
func (r *PlaceholderResolver) findLatestSemanticVersion(directory, prefix, suffix string) string {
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
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if prefix != "" && !strings.HasPrefix(name, prefix) {
			continue
		}
		if suffix != "" && !strings.HasSuffix(name, suffix) {
			continue
		}
		if m := semverPattern.FindString(name); m != "" {
			if v, err := parseSemanticVersion(m); err == nil {
				versions = append(versions, v)
			}
		}
	}
	if len(versions) == 0 {
		return ""
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].less(versions[j]) })
	return versions[len(versions)-1].String()
}

// semanticVersion 语义版本号，支持四段式。
type semanticVersion struct {
	major, minor, patch, revision int
}

func parseSemanticVersion(s string) (semanticVersion, error) {
	m := semverPattern.FindStringSubmatch(s)
	if m == nil {
		return semanticVersion{}, fmt.Errorf("无效的语义版本格式: %s", s)
	}
	v := semanticVersion{}
	v.major, _ = strconv.Atoi(m[1])
	v.minor, _ = strconv.Atoi(m[2])
	v.patch, _ = strconv.Atoi(m[3])
	if m[4] != "" {
		v.revision, _ = strconv.Atoi(m[4])
	}
	return v, nil
}

func (v semanticVersion) less(o semanticVersion) bool {
	if v.major != o.major {
		return v.major < o.major
	}
	if v.minor != o.minor {
		return v.minor < o.minor
	}
	if v.patch != o.patch {
		return v.patch < o.patch
	}
	return v.revision < o.revision
}

func (v semanticVersion) String() string {
	if v.revision > 0 {
		return fmt.Sprintf("%d.%d.%d.%d", v.major, v.minor, v.patch, v.revision)
	}
	return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
}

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
