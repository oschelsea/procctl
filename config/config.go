// Package config 定义进程控制器的配置模型。
package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 默认值常量（与 Java 版本保持一致）
const (
	defaultPriority              = 0
	defaultAutoStart             = true
	defaultAutoRestart           = true
	defaultMaxRestartCount       = -1
	defaultRestartInterval       = int64(5000)
	defaultHealthCheckInterval   = int64(10000)
	defaultHealthCheckTimeout    = int64(5000)
	defaultHealthCheckInitDelay  = int64(10000)
	defaultMaxHealthCheckFailure = 6
	defaultShutdownTimeout       = int64(5000)
	defaultEnabled               = true
	defaultRestartOnNormalExit   = false
)

// ControllerConfig 控制器配置。
type ControllerConfig struct {
	Processes []*ProcessConfig `yaml:"processes"`
}

// ProcessConfig 单个受管进程的配置。
//
// 具有非零默认值的字段使用指针类型，以便区分“未配置”与“显式配置为零值”。
type ProcessConfig struct {
	Name             string            `yaml:"name"`
	DisplayName      string            `yaml:"displayName"`
	Command          string            `yaml:"command"`
	Args             []string          `yaml:"args"`
	WorkingDirectory string            `yaml:"workingDirectory"`
	Environment      map[string]string `yaml:"environment"`

	Priority *int `yaml:"priority"`

	AutoStart       *bool  `yaml:"autoStart"`
	AutoRestart     *bool  `yaml:"autoRestart"`
	MaxRestartCount *int   `yaml:"maxRestartCount"`
	RestartInterval *int64 `yaml:"restartInterval"`

	// RestartOnNormalExit 控制进程以退出码 0 正常退出后是否仍自动重启。
	RestartOnNormalExit *bool `yaml:"restartOnNormalExit"`

	HealthCheckPort         int    `yaml:"healthCheckPort"`
	HealthCheckPath         string `yaml:"healthCheckPath"`
	HealthCheckInterval     *int64 `yaml:"healthCheckInterval"`
	HealthCheckTimeout      *int64 `yaml:"healthCheckTimeout"`
	HealthCheckInitialDelay *int64 `yaml:"healthCheckInitialDelay"`
	MaxHealthCheckFailures  *int   `yaml:"maxHealthCheckFailures"`

	Dependencies []string `yaml:"dependencies"`

	RedirectOutput        bool   `yaml:"redirectOutput"`
	StdoutFile            string `yaml:"stdoutFile"`
	StderrFile            string `yaml:"stderrFile"`
	RedirectErrorToStdout bool   `yaml:"redirectErrorToStdout"`
	VisibleConsole        bool   `yaml:"visibleConsole"`
	Enabled               *bool  `yaml:"enabled"`

	ShutdownCommand string   `yaml:"shutdownCommand"`
	ShutdownArgs    []string `yaml:"shutdownArgs"`
	ShutdownTimeout *int64   `yaml:"shutdownTimeout"`

	FindProcessCommandLineKeywords []string `yaml:"findProcessCommandLineKeywords"`

	// CleanupByPort 为 true 时，清理操作允许按 healthCheckPort 端口匹配杀进程
	// （用于清理非本控制器启动的进程）；默认 false，仅告警不杀，避免误杀占用端口的无关程序。
	CleanupByPort bool `yaml:"cleanupByPort"`
}

// ApplyDefaults 为所有未显式配置的字段填充默认值。
func (p *ProcessConfig) ApplyDefaults() {
	setInt := func(dst **int, v int) {
		if *dst == nil {
			*dst = &v
		}
	}
	setBool := func(dst **bool, v bool) {
		if *dst == nil {
			*dst = &v
		}
	}
	setInt64 := func(dst **int64, v int64) {
		if *dst == nil {
			*dst = &v
		}
	}

	setInt(&p.Priority, defaultPriority)
	setBool(&p.AutoStart, defaultAutoStart)
	setBool(&p.AutoRestart, defaultAutoRestart)
	setInt(&p.MaxRestartCount, defaultMaxRestartCount)
	setInt64(&p.RestartInterval, defaultRestartInterval)
	setBool(&p.RestartOnNormalExit, defaultRestartOnNormalExit)
	setInt64(&p.HealthCheckInterval, defaultHealthCheckInterval)
	setInt64(&p.HealthCheckTimeout, defaultHealthCheckTimeout)
	setInt64(&p.HealthCheckInitialDelay, defaultHealthCheckInitDelay)
	setInt(&p.MaxHealthCheckFailures, defaultMaxHealthCheckFailure)
	setInt64(&p.ShutdownTimeout, defaultShutdownTimeout)
	setBool(&p.Enabled, defaultEnabled)
}

// GetPriority 返回启动优先级。
func (p *ProcessConfig) GetPriority() int { return *p.Priority }

// IsAutoStart 返回是否自动启动。
func (p *ProcessConfig) IsAutoStart() bool { return *p.AutoStart }

// IsAutoRestart 返回是否自动重启。
func (p *ProcessConfig) IsAutoRestart() bool { return *p.AutoRestart }

// IsRestartOnNormalExit 返回进程以退出码 0 正常退出后是否仍自动重启。
func (p *ProcessConfig) IsRestartOnNormalExit() bool { return *p.RestartOnNormalExit }

// GetMaxRestartCount 返回最大重启次数，-1 表示无限制。
func (p *ProcessConfig) GetMaxRestartCount() int { return *p.MaxRestartCount }

// GetRestartInterval 返回重启间隔（毫秒）。
func (p *ProcessConfig) GetRestartInterval() int64 { return *p.RestartInterval }

// GetHealthCheckInterval 返回健康检查间隔（毫秒）。
func (p *ProcessConfig) GetHealthCheckInterval() int64 { return *p.HealthCheckInterval }

// GetHealthCheckTimeout 返回健康检查超时时间（毫秒）。
func (p *ProcessConfig) GetHealthCheckTimeout() int64 { return *p.HealthCheckTimeout }

// GetHealthCheckInitialDelay 返回健康检查初始延迟（毫秒）。
func (p *ProcessConfig) GetHealthCheckInitialDelay() int64 { return *p.HealthCheckInitialDelay }

// GetMaxHealthCheckFailures 返回健康检查最大失败次数。
func (p *ProcessConfig) GetMaxHealthCheckFailures() int { return *p.MaxHealthCheckFailures }

// IsEnabled 返回是否启用该进程。
func (p *ProcessConfig) IsEnabled() bool { return *p.Enabled }

// GetShutdownTimeout 返回关闭超时时间（毫秒）。
func (p *ProcessConfig) GetShutdownTimeout() int64 { return *p.ShutdownTimeout }

// IsCleanupByPort 返回清理时是否允许按健康检查端口匹配杀进程。
func (p *ProcessConfig) IsCleanupByPort() bool { return p.CleanupByPort }

// WorkingDirectoryFile 返回工作目录的绝对路径。
func (p *ProcessConfig) WorkingDirectoryFile() string {
	if strings.TrimSpace(p.WorkingDirectory) != "" {
		if abs, err := filepath.Abs(p.WorkingDirectory); err == nil {
			return abs
		}
	}
	if abs, err := filepath.Abs("."); err == nil {
		return abs
	}
	return "."
}

// ParsedCommand 返回解析后的启动命令。
func (p *ProcessConfig) ParsedCommand() string { return p.parseCommand(p.Command) }

// ParsedShutdownCommand 返回解析后的关闭命令。
func (p *ProcessConfig) ParsedShutdownCommand() string { return p.parseCommand(p.ShutdownCommand) }

// parseCommand 解析命令：
//   - Windows 上将主命令中的 "/" 替换为 "\"
//   - 若命令文件在工作目录下存在，则返回其绝对路径
func (p *ProcessConfig) parseCommand(cmd string) string {
	if cmd == "" {
		return cmd
	}
	parsed := cmd
	if runtime.GOOS == "windows" && strings.Contains(cmd, "/") {
		parsed = strings.ReplaceAll(cmd, "/", "\\")
	}
	full := filepath.Join(p.WorkingDirectoryFile(), parsed)
	if st, err := os.Stat(full); err == nil && !st.IsDir() {
		if abs, err := filepath.Abs(full); err == nil {
			return abs
		}
	}
	return parsed
}
