// 进程控制器 —— 通用的进程启停管理工具，进程崩溃时自动重启。
// 本文件仅保留入口与命令行解析，业务逻辑位于 internal/ 各包。
package main

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
	operation      string // "" / start / stop / status / restart / reload / install / uninstall / ctl
	ctlAction      string // ctl 的子命令：status / start / stop / restart / stop-all
	ctlName        string // ctl 操作的进程名
	daemonMode     bool
	serviceMode    bool
	force          bool
	help           bool
	version        bool
	workdir        string
}

// parseArgs 解析命令行参数。
// 兼容两种风格：procctl [config.yml] [--daemon]、procctl start|stop|status|restart|reload|install|uninstall [config.yml]。
// 另有 procctl ctl <子命令> [进程名]：其后的参数全部属于 ctl，进程名可以与上述操作同名。
func parseArgs(args []string) (*options, error) {
	opts := &options{configFile: "processes.yml"}
	setWorkdir := func(dir string) error {
		if dir == "" {
			return fmt.Errorf("--workdir 需要一个路径参数")
		}
		if opts.workdir != "" {
			return fmt.Errorf("重复指定 --workdir: %s", dir)
		}
		opts.workdir = dir
		return nil
	}
parsing:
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
			if err := setWorkdir(args[i]); err != nil {
				return nil, err
			}
		case "--config":
			i++
			if i >= len(args) || args[i] == "" {
				return nil, fmt.Errorf("--config 需要一个配置文件参数")
			}
			if opts.configExplicit {
				return nil, fmt.Errorf("重复指定配置文件: %s", args[i])
			}
			opts.configFile = args[i]
			opts.configExplicit = true
		case "ctl":
			if opts.operation != "" {
				return nil, fmt.Errorf("不能同时指定多个操作: %s 与 %s", opts.operation, arg)
			}
			opts.operation = arg
			if err := parseCtlArgs(opts, args[i+1:]); err != nil {
				return nil, err
			}
			break parsing
		case "start", "stop", "status", "restart", "reload", "install", "uninstall":
			if opts.operation != "" {
				return nil, fmt.Errorf("不能同时指定多个操作: %s 与 %s", opts.operation, arg)
			}
			opts.operation = arg
		default:
			if strings.HasPrefix(arg, "--workdir=") {
				if err := setWorkdir(strings.TrimPrefix(arg, "--workdir=")); err != nil {
					return nil, err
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
			if arg == "" {
				return nil, fmt.Errorf("配置文件路径不能为空")
			}
			if opts.configExplicit {
				return nil, fmt.Errorf("多余的位置参数: %s", arg)
			}
			opts.configFile = arg
			opts.configExplicit = true
		}
	}
	if err := opts.validate(); err != nil {
		return nil, err
	}
	return opts, nil
}

// validate 检查各选项能否一起使用。不起作用的选项一律报错而不是忽略：
// 用户以为它生效了，操作却落到了别的产品上，或以别的方式执行。
func (o *options) validate() error {
	if o.help || o.version {
		return nil
	}
	if o.serviceMode && (o.operation != "" || o.daemonMode) {
		return fmt.Errorf("--service 由服务管理器使用，不能与其他操作或 --daemon 一起指定")
	}
	if o.daemonMode && o.operation != "" {
		return fmt.Errorf("--daemon 以前台守护模式运行控制器，不能与 %s 一起使用", o.operation)
	}
	if o.force && o.operation != "stop" && o.operation != "restart" {
		return fmt.Errorf("--force 只能与 stop、restart 一起使用")
	}
	if o.workdir != "" && !o.serviceMode && o.operation != "install" && o.operation != "uninstall" {
		return fmt.Errorf("--workdir 只能与 install、uninstall 一起使用；其他操作请先切换到产品目录")
	}
	if o.configExplicit {
		switch o.operation {
		case "status", "ctl":
			return fmt.Errorf("%s 作用于当前目录中运行的控制器，不接受配置文件: %s", o.operation, o.configFile)
		case "uninstall":
			return fmt.Errorf("uninstall 不接受参数 %s；要卸载其他目录的产品请使用 --workdir <目录>", o.configFile)
		}
	}
	return nil
}

// parseCtlArgs 解析 procctl ctl 之后的参数：<子命令> [进程名]。
func parseCtlArgs(opts *options, args []string) error {
	var positional []string
	for _, arg := range args {
		switch {
		case arg == "--help" || arg == "-h":
			opts.help = true
		case strings.HasPrefix(arg, "-"):
			return fmt.Errorf("ctl 不支持的参数: %s", arg)
		default:
			positional = append(positional, arg)
		}
	}
	if opts.help {
		return nil
	}
	if len(positional) == 0 {
		return fmt.Errorf("ctl 需要一个子命令: %s", strings.Join(control.ProcessActionNames(), " / "))
	}
	if len(positional) > 2 {
		return fmt.Errorf("ctl 的多余参数: %s", strings.Join(positional[2:], " "))
	}
	opts.ctlAction = positional[0]
	if len(positional) == 2 {
		opts.ctlName = positional[1]
	}
	return control.ValidateProcessAction(opts.ctlAction, opts.ctlName)
}

// resolveDefaultConfigFile 决定未显式指定配置文件时的默认文件：
// 优先 processes.yml，不存在时回退到 config.yml。
func resolveDefaultConfigFile() string { return defaultConfigFileIn("") }

// defaultConfigFileIn 按同样的规则在 dir（为空表示当前目录）中选择默认配置文件。
func defaultConfigFileIn(dir string) string {
	for _, name := range []string{"processes.yml", "config.yml"} {
		if path := filepath.Join(dir, name); fileExists(path) {
			return path
		}
	}
	return filepath.Join(dir, "processes.yml")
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

	// 未显式指定配置文件时，默认使用 processes.yml，不存在时回退到 config.yml。
	// install --workdir 登记的是另一个产品目录，默认配置也要取自那里，而不是当前目录。
	if !opts.configExplicit {
		opts.configFile = defaultConfigFileIn(opts.workdir)
	}

	app.SetupLogging()

	dir := app.DataDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		slog.Error("无法创建数据目录", "dir", dir, "err", err)
		os.Exit(1)
	}

	// 运维操作（start/stop/status/restart/reload/ctl）不需要持有实例锁，各自处理并发判断
	switch opts.operation {
	case "start":
		os.Exit(control.RunStartOperation(opts.configFile, dir))
	case "stop":
		os.Exit(control.RunStopOperation(opts.configFile, opts.configExplicit, dir, opts.force))
	case "status":
		os.Exit(control.RunStatusOperation(dir))
	case "restart":
		os.Exit(control.RunRestartOperation(opts.configFile, opts.configExplicit, dir, opts.force))
	case "reload":
		os.Exit(control.RunReloadOperation(opts.configFile, opts.configExplicit, dir))
	case "ctl":
		os.Exit(control.RunProcessOperation(dir, opts.ctlAction, opts.ctlName))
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
	fmt.Println("  procctl restart [config.yml] [--force] 重启控制器")
	fmt.Println("  procctl reload                      重新读取配置，只处理新增/删除/有变化的进程，其余保持运行")
	fmt.Println("  procctl status                      查看控制器与进程状态")
	fmt.Println("  procctl ctl status [进程名]         查看受管进程状态（控制器须在运行）")
	fmt.Println("  procctl ctl start <进程名>          启动单个受管进程（控制器保持运行，下同）")
	fmt.Println("  procctl ctl stop <进程名>           停止单个受管进程")
	fmt.Println("  procctl ctl restart <进程名>        重启单个受管进程")
	fmt.Println("  procctl ctl stop-all                停止全部受管进程")
	fmt.Println("  procctl install [config.yml]        安装开机自启服务（Windows 服务 / Linux systemd）")
	fmt.Println("  procctl uninstall                   卸载开机自启服务")
	fmt.Println("  procctl --help | --version          帮助 / 版本号")
	fmt.Println()
	fmt.Println("配置文件默认为当前目录下的 processes.yml（不存在时回退 config.yml）；数据目录默认为 data/。")
	fmt.Println("install/uninstall 作用于当前目录（或 --workdir <目录> 指定的产品根目录），服务名基于目录名生成。")
	fmt.Println("交互模式下输入 'help' 查看可用命令。")
}
