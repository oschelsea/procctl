package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// 运行时配置默认值。
const (
	defaultMaxAttempts         = -1
	defaultRestartInitialDelay = time.Second
	defaultRestartMaxDelay     = 5 * time.Minute
	defaultRestartMultiplier   = 2.0
	defaultRestartJitter       = 0.20
	defaultRestartResetAfter   = time.Hour
	defaultHealthInitialDelay  = 10 * time.Second
	defaultHealthInterval      = 10 * time.Second
	defaultHealthTimeout       = 5 * time.Second
	defaultFailureThreshold    = 6
	defaultShutdownTimeout     = 5 * time.Second
	defaultOutputMaxBackups    = 5
)

type yamlDuration struct{ time.Duration }

func (d *yamlDuration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration 必须是字符串或整数")
	}
	if milliseconds, err := strconv.ParseInt(node.Value, 10, 64); err == nil {
		if milliseconds > math.MaxInt64/int64(time.Millisecond) || milliseconds < math.MinInt64/int64(time.Millisecond) {
			return fmt.Errorf("duration 毫秒值溢出: %s", node.Value)
		}
		d.Duration = time.Duration(milliseconds) * time.Millisecond
		return nil
	}
	value, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("无效 duration %q: %w", node.Value, err)
	}
	d.Duration = value
	return nil
}

// yamlInt 整数。yaml 库把 2.5 解码到 int 时会直接截断成 2，配置就在不提示的情况下变了含义
// （如 maxAttempts: 0.5 变成 0，即不重启），因此带小数部分的值一律拒绝。
type yamlInt int

func (i *yamlInt) UnmarshalYAML(node *yaml.Node) error {
	var number float64
	if err := node.Decode(&number); err != nil || number != math.Trunc(number) {
		return fmt.Errorf("第 %d 行：应为整数，实际为 %q", node.Line, node.Value)
	}
	return node.Decode((*int)(i))
}

// yamlByteSize 字节数：可写整数（字节），也可带单位 B、KB、MB、GB（按 1024 进位，不区分大小写，
// KiB/MiB/GiB 与 K/M/G 等价），数值部分允许小数，例如 512KB、50MB、1.5GB。
type yamlByteSize struct{ Bytes int64 }

func (b *yamlByteSize) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("大小必须是整数或带单位的字符串")
	}
	text := strings.TrimSpace(node.Value)
	split := len(text)
	for split > 0 && !strings.ContainsRune("0123456789.", rune(text[split-1])) {
		split--
	}
	number, unit := strings.TrimSpace(text[:split]), strings.ToUpper(strings.TrimSpace(text[split:]))
	var multiplier float64
	switch unit {
	case "", "B":
		multiplier = 1
	case "K", "KB", "KIB":
		multiplier = 1 << 10
	case "M", "MB", "MIB":
		multiplier = 1 << 20
	case "G", "GB", "GIB":
		multiplier = 1 << 30
	default:
		return fmt.Errorf("无效的大小 %q：单位只支持 B、KB、MB、GB", node.Value)
	}
	value, err := strconv.ParseFloat(number, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("无效的大小 %q", node.Value)
	}
	bytes := value * multiplier
	if bytes < 0 || bytes >= math.MaxInt64 {
		return fmt.Errorf("大小超出范围: %q", node.Value)
	}
	b.Bytes = int64(bytes)
	return nil
}

// fileConfig 是 YAML 输入 DTO。
type fileConfig struct {
	Version   yamlInt        `yaml:"version"`
	Processes []*processFile `yaml:"processes"`
}

type processFile struct {
	Name         string       `yaml:"name"`
	DisplayName  string       `yaml:"displayName"`
	Enabled      *bool        `yaml:"enabled"`
	Priority     yamlInt      `yaml:"priority"`
	AutoStart    *bool        `yaml:"autoStart"`
	Dependencies []string     `yaml:"dependencies"`
	Exec         execFile     `yaml:"exec"`
	Restart      restartFile  `yaml:"restart"`
	Health       *healthFile  `yaml:"health"`
	Shutdown     shutdownFile `yaml:"shutdown"`
	Output       outputFile   `yaml:"output"`
	Cleanup      cleanupFile  `yaml:"cleanup"`
}

type execFile struct {
	Command        string            `yaml:"command"`
	Args           []string          `yaml:"args"`
	WorkingDir     string            `yaml:"workingDirectory"`
	Environment    map[string]string `yaml:"environment"`
	VisibleConsole bool              `yaml:"visibleConsole"`
}

type restartFile struct {
	Policy       RestartPolicy `yaml:"policy"`
	MaxAttempts  *yamlInt      `yaml:"maxAttempts"`
	InitialDelay *yamlDuration `yaml:"initialDelay"`
	MaxDelay     *yamlDuration `yaml:"maxDelay"`
	Multiplier   *float64      `yaml:"multiplier"`
	Jitter       *float64      `yaml:"jitter"`
	ResetAfter   *yamlDuration `yaml:"resetAfter"`
}

type healthFile struct {
	Type             HealthType    `yaml:"type"`
	Address          string        `yaml:"address"`
	Path             string        `yaml:"path"`
	InitialDelay     *yamlDuration `yaml:"initialDelay"`
	StartPeriod      *yamlDuration `yaml:"startPeriod"`
	Interval         *yamlDuration `yaml:"interval"`
	Timeout          *yamlDuration `yaml:"timeout"`
	FailureThreshold *yamlInt      `yaml:"failureThreshold"`
}

type shutdownFile struct {
	Command string        `yaml:"command"`
	Args    []string      `yaml:"args"`
	Timeout *yamlDuration `yaml:"timeout"`
}

type outputFile struct {
	Redirect              bool          `yaml:"redirect"`
	StdoutFile            string        `yaml:"stdoutFile"`
	StderrFile            string        `yaml:"stderrFile"`
	RedirectErrorToStdout bool          `yaml:"redirectErrorToStdout"`
	MaxSize               *yamlByteSize `yaml:"maxSize"`
	MaxBackups            *yamlInt      `yaml:"maxBackups"`
}

type cleanupFile struct {
	CommandLineKeywords []string `yaml:"commandLineKeywords"`
	ByPort              bool     `yaml:"byPort"`
}

// decodeKnownFields 从节点树严格解码到 out（结构体指针）：出现未定义的字段时报错。
// yaml.Node.Decode 没有 Decoder.KnownFields 的对应选项，未知字段在这里自行检查，报错格式与其一致。
func decodeKnownFields(root *yaml.Node, out any) error {
	checker := unknownFieldChecker{visited: map[nodeWithType]bool{}}
	checker.check(root, reflect.TypeOf(out).Elem())
	problems := checker.problems
	if err := decodeNode(root, out); err != nil {
		var typeErr *yaml.TypeError
		if !errors.As(err, &typeErr) {
			return err
		}
		problems = append(problems, typeErr.Errors...)
	}
	if len(problems) > 0 {
		return &yaml.TypeError{Errors: problems}
	}
	return nil
}

// decodeNode 等同于 node.Decode，但把 yaml 库内部的 panic 转成错误：<< 合并键的内容不是映射、
// 又含有以映射为键的条目时它会直接崩溃。配置写错只能报错，不能让控制器带着堆栈退出。
func decodeNode(node *yaml.Node, out any) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("第 %d 行起的内容不是有效的配置结构: %v", node.Line, cause)
		}
	}()
	return node.Decode(out)
}

type nodeWithType struct {
	node *yaml.Node
	typ  reflect.Type
}

// unknownFieldChecker 对照目标类型检查节点树中的字段名。
type unknownFieldChecker struct {
	problems []string
	// visited 使被多处引用的锚点只报告一次，也避免自引用的锚点造成无限递归。
	visited map[nodeWithType]bool
}

var yamlUnmarshalerType = reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()

func (c *unknownFieldChecker) check(node *yaml.Node, typ reflect.Type) {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	key := nodeWithType{node, typ}
	// 自行解码的类型（时长、大小）没有子字段；节点种类与类型不符的情况由解码报告。
	if node == nil || c.visited[key] || reflect.PointerTo(typ).Implements(yamlUnmarshalerType) {
		return
	}
	c.visited[key] = true
	switch {
	case node.Kind == yaml.AliasNode:
		c.check(node.Alias, typ)
	case node.Kind == yaml.SequenceNode && typ.Kind() == reflect.Slice:
		for _, item := range node.Content {
			// 解码器会丢弃字符串列表中的空值，使后面的参数整体前移。
			if typ.Elem().Kind() == reflect.String && isNullNode(item) {
				c.problems = append(c.problems, fmt.Sprintf("line %d: 列表中有一项没有值；需要空字符串时请写成 \"\"", item.Line))
				continue
			}
			c.check(item, typ.Elem())
		}
	case node.Kind == yaml.MappingNode && typ.Kind() == reflect.Struct:
		for i := 0; i+1 < len(node.Content); i += 2 {
			name, value := node.Content[i], node.Content[i+1]
			if name.ShortTag() == "!!merge" {
				c.checkMerge(value, typ)
				continue
			}
			if name.Kind == yaml.AliasNode {
				name = name.Alias
			}
			if name.Kind != yaml.ScalarNode || name.ShortTag() == "!!null" {
				continue // 不是有效的字段名
			}
			field, ok := yamlField(typ, name.Value)
			if !ok {
				c.problems = append(c.problems, fmt.Sprintf("line %d: field %s not found in type %s", node.Content[i].Line, name.Value, typ))
				continue
			}
			c.check(value, field)
		}
	}
}

func isNullNode(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node.Kind == yaml.ScalarNode && node.ShortTag() == "!!null"
}

// checkMerge 检查合并键（<<: *anchor 或 <<: [*a, *b]）引入的字段。
func (c *unknownFieldChecker) checkMerge(value *yaml.Node, typ reflect.Type) {
	if value.Kind != yaml.SequenceNode {
		c.check(value, typ)
		return
	}
	for _, item := range value.Content {
		c.check(item, typ)
	}
}

// yamlField 返回结构体中以 name 为 yaml 名称的字段的类型。
func yamlField(typ reflect.Type, name string) (reflect.Type, bool) {
	for i := 0; i < typ.NumField(); i++ {
		if field := typ.Field(i); field.Tag.Get("yaml") == name {
			return field.Type, true
		}
	}
	return nil, false
}

// decodeFile 严格解码嵌套格式配置并构建不可变运行时配置。
func (l *ConfigLoader) decodeFile(root *yaml.Node, baseDir string) (*ControllerConfig, error) {
	// 直接从节点树解码，不重新序列化：节点带有源文件的行号，报错才能指到用户文件中的位置。
	var raw fileConfig
	if err := decodeKnownFields(root, &raw); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	if raw.Version != CurrentVersion {
		return nil, fmt.Errorf("不支持的配置版本: %d", raw.Version)
	}
	if len(raw.Processes) == 0 {
		return nil, fmt.Errorf("进程配置列表不能为空")
	}
	config := &ControllerConfig{Version: CurrentVersion, Specs: make([]ProcessSpec, 0, len(raw.Processes))}
	for index, item := range raw.Processes {
		if item == nil {
			return nil, fmt.Errorf("配置文件中存在空的进程条目（processes 第 %d 项），请检查 YAML 格式", index+1)
		}
		spec, err := l.buildSpec(*item, baseDir)
		if err != nil {
			return nil, err
		}
		config.Specs = append(config.Specs, spec)
	}
	if err := validateSpecs(config.Specs); err != nil {
		return nil, err
	}
	for _, warning := range outputWarnings(config.Specs) {
		slog.Warn(warning)
	}
	slog.Debug(fmt.Sprintf("配置加载完成，进程数量: %d", len(config.Specs)))
	return config, nil
}

// buildSpec 将 YAML DTO 转换为运行时配置：填充默认值、解析相对路径与占位符。
func (l *ConfigLoader) buildSpec(item processFile, baseDir string) (ProcessSpec, error) {
	workDir := strings.TrimSpace(item.Exec.WorkingDir)
	if workDir == "" {
		workDir = baseDir
	} else if !filepath.IsAbs(workDir) {
		workDir = filepath.Join(baseDir, workDir)
	}
	// 去掉结尾的分隔符，否则写成 app-${LATEST_SEMANTIC_VERSION}/ 时占位符不在路径的最后一段，无法解析。
	workDir = filepath.Clean(workDir)
	// 工作目录本身可能含占位符，以 baseDir 为基准解析最新版本号子目录，供后续版本号查找使用
	workDir = l.resolveLatestDirIn(workDir, baseDir)
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return ProcessSpec{}, fmt.Errorf("进程 %s 工作目录无效: %w", item.Name, err)
	}
	workDir = absWorkDir

	args := make([]string, len(item.Exec.Args))
	for i, arg := range item.Exec.Args {
		args[i] = l.resolveLatestIn(arg, workDir)
	}
	shutdownArgs := make([]string, len(item.Shutdown.Args))
	for i, arg := range item.Shutdown.Args {
		shutdownArgs[i] = l.resolveLatestIn(arg, workDir)
	}
	environment := make(map[string]string, len(item.Exec.Environment))
	for key, value := range item.Exec.Environment {
		environment[key] = l.resolveLatestIn(value, workDir)
	}

	restart := RestartSpec{
		Policy:       item.Restart.Policy,
		MaxAttempts:  defaultMaxAttempts,
		InitialDelay: defaultRestartInitialDelay,
		MaxDelay:     defaultRestartMaxDelay,
		Multiplier:   defaultRestartMultiplier,
		Jitter:       defaultRestartJitter,
		ResetAfter:   defaultRestartResetAfter,
	}
	if restart.Policy == "" {
		restart.Policy = RestartOnFailure
	}
	if item.Restart.MaxAttempts != nil {
		restart.MaxAttempts = int(*item.Restart.MaxAttempts)
	}
	if item.Restart.InitialDelay != nil {
		restart.InitialDelay = item.Restart.InitialDelay.Duration
	}
	if item.Restart.MaxDelay != nil {
		restart.MaxDelay = item.Restart.MaxDelay.Duration
	}
	if item.Restart.Multiplier != nil {
		restart.Multiplier = *item.Restart.Multiplier
	}
	if item.Restart.Jitter != nil {
		restart.Jitter = *item.Restart.Jitter
	}
	if item.Restart.ResetAfter != nil {
		restart.ResetAfter = item.Restart.ResetAfter.Duration
	}

	health := HealthSpec{Type: HealthDisabled}
	if item.Health != nil {
		health = HealthSpec{
			Type:             item.Health.Type,
			Address:          item.Health.Address,
			Path:             item.Health.Path,
			InitialDelay:     defaultHealthInitialDelay,
			Interval:         defaultHealthInterval,
			Timeout:          defaultHealthTimeout,
			FailureThreshold: defaultFailureThreshold,
		}
		if health.Type == "" {
			health.Type = HealthTCP
		}
		if item.Health.InitialDelay != nil {
			health.InitialDelay = item.Health.InitialDelay.Duration
		}
		if item.Health.StartPeriod != nil {
			health.StartPeriod = item.Health.StartPeriod.Duration
		}
		if item.Health.Interval != nil {
			health.Interval = item.Health.Interval.Duration
		}
		if item.Health.Timeout != nil {
			health.Timeout = item.Health.Timeout.Duration
		}
		if item.Health.FailureThreshold != nil {
			health.FailureThreshold = int(*item.Health.FailureThreshold)
		}
	}

	var outputMaxSize int64
	if item.Output.MaxSize != nil {
		outputMaxSize = item.Output.MaxSize.Bytes
	}
	outputMaxBackups := defaultOutputMaxBackups
	if item.Output.MaxBackups != nil {
		outputMaxBackups = int(*item.Output.MaxBackups)
	}

	shutdownTimeout := defaultShutdownTimeout
	if item.Shutdown.Timeout != nil {
		shutdownTimeout = item.Shutdown.Timeout.Duration
	}

	enabled := true
	if item.Enabled != nil {
		enabled = *item.Enabled
	}
	autoStart := true
	if item.AutoStart != nil {
		autoStart = *item.AutoStart
	}
	// 通过环境变量控制进程启用状态，例如 web-app -> WEB_APP_ENABLED
	if item.Name != "" {
		envVarName := strings.ToUpper(strings.ReplaceAll(item.Name, "-", "_")) + "_ENABLED"
		enabled = l.placeholder.resolveBoolean(envVarName, enabled)
		slog.Debug(fmt.Sprintf("进程 %s 的启用状态设置为: %v", item.Name, enabled))
	}

	return ProcessSpec{
		Name:         item.Name,
		DisplayName:  item.DisplayName,
		Enabled:      enabled,
		Priority:     int(item.Priority),
		AutoStart:    autoStart,
		Dependencies: append([]string(nil), item.Dependencies...),
		Exec: ExecSpec{
			Command:        resolveCommandPath(l.resolveLatestIn(item.Exec.Command, workDir), workDir),
			Args:           args,
			WorkingDir:     workDir,
			Environment:    environment,
			VisibleConsole: item.Exec.VisibleConsole,
		},
		Restart: restart,
		Health:  health,
		Shutdown: ShutdownSpec{
			Command: resolveCommandPath(l.resolveLatestIn(item.Shutdown.Command, workDir), workDir),
			Args:    shutdownArgs,
			Timeout: shutdownTimeout,
		},
		Output: OutputSpec{
			Redirect:              item.Output.Redirect,
			StdoutFile:            resolveOptionalPath(l.resolveLatestIn(item.Output.StdoutFile, workDir), workDir),
			StderrFile:            resolveOptionalPath(l.resolveLatestIn(item.Output.StderrFile, workDir), workDir),
			RedirectErrorToStdout: item.Output.RedirectErrorToStdout,
			MaxSize:               outputMaxSize,
			MaxBackups:            outputMaxBackups,
		},
		Cleanup: CleanupSpec{
			CommandLineKeywords: append([]string(nil), item.Cleanup.CommandLineKeywords...),
			ByPort:              item.Cleanup.ByPort,
		},
	}, nil
}

// resolveCommandPath 解析启动/关闭命令：
//   - Windows 上将命令中的 "/" 替换为 "\"
//   - 若命令文件在工作目录下存在，则返回其绝对路径；Windows 上可以省略扩展名
func resolveCommandPath(command, workDir string) string {
	if command == "" {
		return command
	}
	parsed := command
	if runtime.GOOS == "windows" && strings.Contains(command, "/") {
		parsed = strings.ReplaceAll(command, "/", "\\")
	}
	if filepath.IsAbs(parsed) {
		return parsed
	}
	full := filepath.Join(workDir, parsed)
	if runtime.GOOS == "windows" {
		// 省略扩展名的命令（app 指 app.exe，run 指 run.cmd）按 PATHEXT 补全。os/exec 只在 PATH 中查找不带路径的命令名，
		// 不看子进程的工作目录：不在这里补全，工作目录中的程序就只有写出扩展名才能启动，
		// 而可见控制台模式（由 start 查找）和其他系统上同样的写法都能启动。
		// 同名的无扩展名文件（如随产品一起发布的 Unix 脚本）在 Windows 上无法执行，因此补全优先。
		if resolved, err := exec.LookPath(full); err == nil {
			if abs, err := filepath.Abs(resolved); err == nil {
				return abs
			}
		}
	}
	if st, err := os.Stat(full); err == nil && !st.IsDir() {
		if abs, err := filepath.Abs(full); err == nil {
			return abs
		}
	}
	return parsed
}

func resolveOptionalPath(path, base string) string {
	path = strings.TrimSpace(path)
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	abs, err := filepath.Abs(filepath.Join(base, path))
	if err != nil {
		return filepath.Join(base, path)
	}
	return abs
}
