# 进程控制器（Go 版）

通用的进程启停管理工具，支持进程崩溃时自动重启。本项目是 Java 版 `process-controller` 的 Go 重写，功能与配置文件格式完全兼容。

## 功能特点

- 通过 YAML 配置文件管理多个进程
- 进程启动顺序控制（优先级）
- 进程依赖关系设置，确保依赖进程先启动成功
- 设置环境变量、工作目录、命令行参数，支持变量占位符
- 内置 `${LATEST_SEMANTIC_VERSION}` 变量，动态获取最新版本号文件
- 进程健康检查（HTTP 健康检查和端口检查）
- 进程崩溃自动重启
- 最大重启次数限制
- 交互式命令行界面
- 结构化日志记录
- 自动清理上次未正常关闭的进程
- 单实例运行（文件锁）

## 技术栈

- Go 1.22+
- `gopkg.in/yaml.v3`（YAML 解析）
- `github.com/shirou/gopsutil/v3`（进程/端口枚举）
- `github.com/gofrs/flock`（跨平台文件锁）

## 快速开始

### 前置要求

- Go 1.22+

### 编译

```bash
# 拉取依赖
go mod tidy

# 编译主程序
go build -o process-controller-go .

# 编译示例服务（可选，用于测试）
go build -o example/console_service.exe   ./example/console_service
go build -o example/test_port_service.exe ./example/test_port_service
```

> Windows 下产物带 `.exe` 后缀；Linux/macOS 下无后缀，请相应调整 `processes.yml` 中的 `command` 路径。

### 运行

```bash
# Windows
process-controller-go.exe processes.yml

# Linux/macOS
./process-controller-go processes.yml

# 仅执行清理操作，不启动进程控制器
./process-controller-go processes.yml --cleanup

# 以守护进程模式运行（无交互式命令行）
./process-controller-go processes.yml --daemon
```

### 环境变量

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `dataDir` | 数据目录（存放锁文件） | `data` |
| `LOG_LEVEL` | 日志级别：debug/info/warn/error | `info` |
| `<NAME>_ENABLED` | 控制进程启用状态（进程名大写、`-` 转 `_`） | `true` |

## 配置文件

配置文件与 Java 版 `processes.yml` 完全兼容，示例见根目录 [`processes.yml`](./processes.yml)。

```yaml
processes:
  - name: webapp
    displayName: "Web应用服务器"
    enabled: true
    command: "java"
    args: [ "webapp-${LATEST_SEMANTIC_VERSION}.jar" ]
    workingDirectory: "./webapp"
    environment:
      NODE_ENV: production
      PORT: 3000
    priority: 10
    autoStart: true
    autoRestart: true
    maxRestartCount: -1
    restartInterval: 5000
    healthCheckPort: 3000
    healthCheckPath: "/health"
    healthCheckInterval: 10000
    healthCheckTimeout: 5000
    healthCheckInitialDelay: 10000
    maxHealthCheckFailures: 6
    dependencies: [ ]
    redirectOutput: false
    stdoutFile: ''
    stderrFile: ''
    redirectErrorToStdout: true
    visibleConsole: false
    shutdownCommand: "curl"
    shutdownArgs: [ "-X", "POST", "http://localhost:3000/shutdown" ]
    shutdownTimeout: 5000
    findProcessCommandLineKeywords: [ "webapp" ]
```

### 占位符

配置中的字符串支持 `${key}` 或 `${key:default}` 占位符，按以下优先级解析：

1. 环境变量
2. 内置变量（`user.dir`、`user.home`、`file.separator`、`path.separator`）
3. 默认值

此外内置 `${LATEST_SEMANTIC_VERSION}` 会在工作目录下自动匹配最大版本号文件，例如 `webapp-1.2.3.jar`。

## 项目结构

```
process-controller-go/
├── main.go                 # 入口：参数解析、文件锁、启动流程
├── config/
│   ├── config.go           # 配置模型（ControllerConfig / ProcessConfig）
│   ├── loader.go           # YAML 加载 + 占位符预处理 + 后处理
│   ├── placeholder.go      # 占位符解析 + LATEST_SEMANTIC_VERSION
│   └── validator.go        # 配置校验（依赖/循环依赖检测）
├── model/
│   ├── status.go           # 进程状态（STOPPED/RUNNING/CRASHED）
│   ├── managed_process.go  # 受管进程状态机
│   ├── pid_unix.go         # Unix 进程存活检测
│   └── pid_windows.go      # Windows 进程存活检测
├── process/
│   ├── manager.go          # 进程启停/依赖/输出重定向
│   ├── health.go           # 端口 + HTTP 健康检查
│   ├── restarter.go        # 自动重启调度
│   ├── cleaner.go          # 遗留进程清理（gopsutil）
│   ├── tree_unix.go        # Unix 进程树终止
│   └── tree_windows.go     # Windows 进程树终止
├── cli/
│   └── shell.go            # 交互式命令（help/status/start/stop/...）
├── example/
│   ├── console_service/    # 控制台服务示例
│   └── test_port_service/  # 端口服务示例
└── processes.yml           # 示例配置
```

## 与 Java 版的差异

| 项 | Java 版 | Go 版 |
| --- | --- | --- |
| 部署 | 需要 JRE 17 | 单一静态二进制 |
| 进程树终止 | `ProcessHandle.children()` 递归 | Unix：进程组信号；Windows：`taskkill /T` |
| 端口查找 | netstat/lsof/ss 命令解析 | gopsutil 连接映射 |
| 日志 | SLF4J + Logback | 标准库 `log/slog` |
| 文件锁 | `FileChannel.tryLock()` | gofrs/flock |

> 注意：Unix 下进程树终止采用进程组信号（子进程以 `Setpgid` 启动），可覆盖绝大多数场景；若子进程主动脱离进程组（detach），需自行处理。
