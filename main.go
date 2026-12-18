// 进程控制器 —— 通用的进程启停管理工具，进程崩溃时自动重启。
// 本文件仅保留入口与命令行解析，业务逻辑位于 internal/ 各包。
package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"procctl/internal/app"
	"procctl/internal/control"
	"procctl/internal/service"
)

const version = "2.0.0"

// options 解析后的命令行选项。
type options struct {
	configFile     string
	configExplicit bool   // 用户是否显式指定了配置文件
	operation      string // "" / start / stop / status / restart / install / uninstall
	daemonMode     bool
	serviceMode    bool
	force          bool
	help           bool
	version        bool
	workdir        string
}

// parseArgs 解析命令行参数。
// 兼容两种风格：procctl [config.yml] [--daemon]、procctl start|stop|status|restart|install|uninstall [config.yml]。
func parseArgs(args []string) (*options, error) {
	opts := &options{configFile: "processes.yml"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--daemon", "-d":
			opts.daemonMode = true
		case "--service":
			opts.serviceMode = true
		case "--force":
			opts.force = true
		case "--help", "-h":
			opts.help = true
		case "--version", "-v":
			opts.version = true
		case "--workdir":
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("--workdir 需要一个路径参数")
			}
			opts.workdir = args[i]
		case "--config":
			i++
			if i >= len(args) {
				return nil, fmt.Errorf("--config 需要一个配置文件参数")
			}
			if opts.configExplicit {
				return nil, fmt.Errorf("重复指定配置文件: %s", args[i])
			}
			opts.configFile = args[i]
			opts.configExplicit = true
		case "start", "stop", "status", "restart", "install", "uninstall":
			if opts.operation != "" {
				return nil, fmt.Errorf("不能同时指定多个操作: %s 与 %s", opts.operation, arg)
			}
			opts.operation = arg
		default:
			if strings.HasPrefix(arg, "--workdir=") {
				opts.workdir = strings.TrimPrefix(arg, "--workdir=")
				if opts.workdir == "" {
					return nil, fmt.Errorf("--workdir 需要一个路径参数")
				}
				continue
			}
			if strings.HasPrefix(arg, "--config=") {
				val := strings.TrimPrefix(arg, "--config=")
				if val == "" {
					return nil, fmt.Errorf("--config 需要一个配置文件参数")
				}
				if opts.configExplicit {
					return nil, fmt.Errorf("重复指定配置文件: %s", val)
				}
				opts.configFile = val
				opts.configExplicit = true
				continue
			}
			if strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("未知参数: %s", arg)
			}
			if opts.configExplicit {
				return nil, fmt.Errorf("多余的位置参数: %s", arg)
			}
			opts.configFile = arg
			opts.configExplicit = true
		}
	}
	return opts, nil
}

// resolveDefaultConfigFile 决定未显式指定配置文件时的默认文件：
// 优先 processes.yml，不存在时回退到 config.yml。
func resolveDefaultConfigFile() string {
	if fileExists("processes.yml") {
		return "processes.yml"
	}
	if fileExists("config.yml") {
		return "config.yml"
	}
	return "processes.yml"
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func main() {
	opts, err := parseArgs(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误：%v\n\n", err)
		printUsage()
		os.Exit(2)
	}
	if opts.help {
		printUsage()
		return
	}
	if opts.version {
		fmt.Println("procctl " + version)
		return
	}

	// 服务模式：Windows 服务启动器在 System32 等工作目录中启动，
	// 必须先切换到产品目录，再初始化相对路径的日志与数据目录。
	if opts.serviceMode {
		if opts.workdir != "" {
			if err := os.Chdir(opts.workdir); err != nil {
				fmt.Fprintf(os.Stderr, "错误：切换工作目录失败: %v\n", err)
				os.Exit(1)
			}
		}
		if !opts.configExplicit {
			opts.configFile = resolveDefaultConfigFile()
		}
		app.SetupLogging()
		os.Exit(service.RunService(opts.configFile, opts.workdir))
	}

	// 未显式指定配置文件时，默认使用 processes.yml，不存在时回退到 config.yml
	if !opts.configExplicit {
		opts.configFile = resolveDefaultConfigFile()
	}

	app.SetupLogging()

	dir := app.DataDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Error("无法创建数据目录", "dir", dir, "err", err)
		os.Exit(1)
	}

	// 运维操作（start/stop/status/restart）不需要持有实例锁，各自处理并发判断
	switch opts.operation {
	case "start":
		os.Exit(control.RunStartOperation(opts.configFile, dir))
	case "stop":
		os.Exit(control.RunStopOperation(opts.configFile, dir, opts.force))
	case "status":
		os.Exit(control.RunStatusOperation(dir))
	case "restart":
		os.Exit(control.RunRestartOperation(opts.configFile, dir, opts.force))
	case "install":
		os.Exit(service.RunInstallOperation(opts.configFile, opts.workdir))
	case "uninstall":
		os.Exit(service.RunUninstallOperation(opts.workdir))
	default:
		os.Exit(app.RunController(opts.configFile, opts.daemonMode, dir))
	}
}

// printUsage 输出命令行用法说明。
func printUsage() {
	fmt.Println("procctl " + version + " —— 通用的进程启停管理工具")
	fmt.Println()
	fmt.Println("用法:")
	fmt.Println("  procctl [config.yml]                前台交互模式运行控制器")
	fmt.Println("  procctl [config.yml] --daemon       前台守护进程模式运行（start 底层同款，输出保留在终端）")
	fmt.Println("  procctl start [config.yml]          后台启动控制器并等待就绪（推荐）")
	fmt.Println("  procctl stop [config.yml] [--force] 优雅停止控制器及所有受管进程")
	fmt.Println("  procctl restart [config.yml]        重启控制器")
	fmt.Println("  procctl status                      查看控制器与进程状态")
	fmt.Println("  procctl install [config.yml]        安装开机自启服务（Windows 服务 / Linux systemd）")
	fmt.Println("  procctl uninstall                   卸载开机自启服务")
	fmt.Println("  procctl --help | --version          帮助 / 版本号")
	fmt.Println()
	fmt.Println("配置文件默认为当前目录下的 processes.yml（不存在时回退 config.yml）；数据目录默认为 data/。")
	fmt.Println("install/uninstall 必须在产品根目录执行，服务名基于目录名生成。")
	fmt.Println("交互模式下输入 'help' 查看可用命令。")
}
