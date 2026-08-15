# 进程控制器

通用的进程启停管理工具，支持进程崩溃时自动重启，以单一静态二进制部署。

## 功能特点

- 通过 YAML 配置文件管理多个进程
- 进程启动顺序控制（优先级）
- 进程依赖关系设置，确保依赖进程先启动成功；依赖启动失败时会定期自动重试
- 设置环境变量、工作目录、命令行参数，支持变量占位符
- 内置 `${LATEST_SEMANTIC_VERSION}` 变量，动态获取最新版本号文件
- 进程健康检查（HTTP 健康检查和端口检查）
- 进程崩溃自动重启（区分正常退出与异常退出）、最大重启次数限制
- 交互式命令行界面
- 结构化日志记录（按大小滚动）
- PID 注册表：记录本控制器启动的进程，清理时精确定位，避免误杀无关进程
- 单实例运行（文件锁）
- 一键运维命令（`start`/`stop`/`status`/`restart`）+ 状态文件 + 控制文件，便于脚本化与多产品部署
- 开机自启（`install`/`uninstall`）：Windows 服务注册 / Linux systemd unit，服务名按产品目录名生成

## 技术栈

- Go 1.26+
- `gopkg.in/yaml.v3`（YAML 解析）
- `github.com/shirou/gopsutil/v4`（进程/端口枚举）
- `github.com/gofrs/flock`（跨平台文件锁）

## 快速开始

### 前置要求

- Go 1.26+

### 编译

```bash
# 拉取依赖
go mod tidy

# 编译主程序
go build -o procctl .

# 编译示例服务（可选，用于测试）
go build -o example/console_service.exe   ./example/console_service
go build -o example/test_port_service.exe ./example/test_port_service
```

> Windows 下产物带 `.exe` 后缀；Linux/macOS 下无后缀，请相应调整 `processes.yml` 中的 `command` 路径。

### 运行

```bash
# 推荐：后台启动控制器（自动拉起所有进程并等待就绪）
./procctl start [processes.yml]

# 查看状态（控制器 + 各进程）
./procctl status

# 优雅停止；控制器未在运行时自动清理残留进程（幂等：执行完保证无受管进程）
./procctl stop [--force]

# 重启控制器
./procctl restart

# 前台交互模式（人工值守调试）
./procctl processes.yml

# 前台守护进程模式：start 命令的内部机制；
# 用 systemd / Windows 服务包装器托管控制器时也用它（前台运行、外部守护）
./procctl processes.yml --daemon

# 安装开机自启服务（Windows 服务 / Linux systemd，需在管理员/root 下执行）
./procctl install

# 卸载开机自启服务
./procctl uninstall

# 查看帮助 / 版本号
./procctl --help
./procctl --version
```

运维命令说明：

| 命令 | 行为 |
| --- | --- |
| `start` | 以脱离终端的后台进程拉起控制器（Windows：DETACHED；Linux：setsid），轮询状态文件直至进程启动完成（最长 60 秒）后返回 |
| `stop` | 控制器在运行：写入 `shutdown` 控制命令并等待优雅退出（最长 120 秒）；控制器未运行：直接按 PID 注册表清理残留进程。执行完保证“无受管进程在跑”；`--force` 超时后强杀控制器并兜底清理 |
| `status` | 读取 `data/status.json` 输出控制器与各进程状态；超过 30 秒未更新视为过期 |
| `restart` | 先 `stop` 再 `start` |
| `install` | 安装开机自启服务；Windows 注册为 Windows 服务（Automatic），Linux 写入 systemd unit 并 enable |
| `uninstall` | 卸载开机自启服务；删除服务/unit，并停止对应服务 |

### 交互式命令

非守护进程模式下启动后进入交互命令行（日志输出到 stderr，命令输出到 stdout，互不干扰）：

| 命令 | 说明 |
| --- | --- |
| `help` | 显示帮助信息 |
| `status [processName]` | 显示进程状态（按优先级排序） |
| `list` | 列出所有进程 |
| `start <name>` | 启动进程（重置重启计数） |
| `stop <name>` | 停止进程（对已崩溃进程会清除崩溃状态） |
| `restart <name>` | 重启进程（重置重启计数） |
| `stop-all` | 停止所有运行中的进程 |
| `exit` / `quit` | 退出程序（自动停止所有进程） |

### 环境变量

| 变量 | 说明 | 默认值 |
| --- | --- | --- |
| `dataDir` | 数据目录（存放锁文件与 PID 注册表 `pids.json`） | `data` |
| `loggingDir` | 日志文件目录 | `logs` |
| `LOG_LEVEL` | 日志级别：debug/info/warn/error | `info` |
| `<NAME>_ENABLED` | 控制进程启用状态（进程名大写、`-` 转 `_`） | `true` |

## 配置文件

配置文件为 YAML 格式，示例见根目录 [`processes.yml`](./processes.yml)。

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
    restartInterval: 1000
    restartOnNormalExit: false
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
    cleanupByPort: false
```

### 占位符

配置中的字符串支持 `${key}` 或 `${key:default}` 占位符，按以下优先级解析：

1. 环境变量
2. 内置变量（`user.dir`、`user.home`、`file.separator`、`path.separator`）
3. 默认值

占位符在 YAML 节点级别解析，**注释中的 `${...}` 不会被解析**；未定义且无默认值的占位符会导致加载失败。

此外内置 `${LATEST_SEMANTIC_VERSION}` 会在工作目录下自动匹配最大版本号文件，例如 `webapp-1.2.3.jar`。该占位符可用于 `command`、`args`、`shutdownCommand`、`shutdownArgs`、`workingDirectory`、`environment`、`stdoutFile`、`stderrFile` 等字段。

## 数据与日志

### 数据目录

默认为 `data/`（可用环境变量 `dataDir` 修改），包含：

- `.procctl.lock`：单实例文件锁，控制器与 `stop` 的清理路径共用，防止控制器运行期间并发清理；
- `pids.json`：PID 注册表，记录本控制器启动的进程（名称、PID、启动时间），正常停止/退出时移除，供清理时精确定位；
- `status.json`：控制器状态快照（控制器 PID、阶段 STARTING/RUNNING/STOPPING/STOPPED、各进程状态），守护进程每 5 秒刷新一次，供 `status` 命令与外部监控读取；
- `control`：控制命令文件（守护进程每秒检测），支持 `shutdown` / `stop-all` / `start <name>` / `stop <name>` / `restart <name>` / `status`，由 `stop` 等运维命令写入。

### 日志

- 同时输出到控制台（stderr）与日志文件（默认 `logs/procctl.log`，可用 `loggingDir` 修改目录）；
- 日志文件按大小滚动：单文件 32MB，最多保留 20 个归档（`procctl.1.log` ~ `procctl.20.log`）；
- `start` 后台守护模式下不输出到终端（stdout/stderr 被丢弃），滚动文件是守护模式的唯一日志来源；主流程 panic 由控制器兜底捕获并写入日志；
- Linux 安装为 systemd 服务时，标准输出/错误由 systemd 收集到 journald（`journalctl -u procctl-<产品>` 查看）；
- 日志级别由 `LOG_LEVEL` 控制：debug/info/warn/error（默认 info）。

## 行为说明

### 退出与重启语义

- 进程以**退出码 0** 退出视为正常退出：状态置为 STOPPED，不会自动重启（记录 INFO 日志）。
- 进程以**非零退出码**退出视为崩溃：状态置为 CRASHED，若 `autoRestart: true` 将按 `restartInterval` 自动重启。
- 设置 `restartOnNormalExit: true` 可让退出码 0 也按崩溃处理并重启。
- 显式 `stop` 一个已崩溃的进程会清除其崩溃状态，不会被自动重启重新拉起。
- 达到 `maxRestartCount` 后停止自动重启（仅提示一次），手动 `start`/`restart` 会重置计数。
- 防崩溃循环：进程启动后不到 1 分钟就崩溃，下次重启至少等待 1 分钟；其余情况按 `restartInterval`（默认 1000ms）等待。
- 稳定运行超过 60 分钟的进程会自动重置重启计数。
- 因依赖启动失败而未能启动的进程会被标记，并由自动重启服务定期重试（间隔取 `restartInterval` 且不小于 10 秒），依赖就绪后自动拉起。

### 崩溃循环防护

针对“进程本身有问题、启动即崩溃”的场景，有三层防护：

1. **节流**：进程启动后 1 分钟内崩溃（含启动后立即退出），下次重启至少等待 1 分钟，不会高频重试；
2. **尝试计数**：“启动后立即崩溃”与“命令始终无效（无法拉起）”的每次尝试都计入重启次数，状态在启动调用返回时同步确定，`maxRestartCount` 保护对这类场景同样生效；
3. **达到上限即停**：达到 `maxRestartCount` 后停止自动重启（仅告警一次），手动 `start`/`restart` 会重置计数并重新尝试。

> 注意：`maxRestartCount` 默认 `-1`（无限制）。对可能出问题的进程建议显式配置有限值（如 `100`），否则持续崩溃的进程会按“至少每分钟一次”的频率无限重试。

### 启动与停止顺序

- 启动：无依赖的进程并行启动，随后有依赖的进程按优先级顺序启动；依赖进程会先启动，若配置了健康检查则等待健康检查结果（最长 `healthCheckInitialDelay + maxHealthCheckFailures × healthCheckInterval`）。
- 停止：按优先级逆序依次停止。
- 启动 60 秒后输出首次状态报告，之后每 10 分钟输出一次。

### 优雅关闭

- 配置了 `shutdownCommand` 时，停止进程会先执行该命令（如调用应用的 shutdown 接口），并等待至多 `shutdownTimeout` 让进程自行退出，超时才强制终止。
- Windows 上强制终止使用 `taskkill /T /F`；对控制台程序而言无 /F 的 taskkill 通常无效，因此优雅关闭主要依赖 `shutdownCommand`。

### 遗留进程清理

- 控制器启动的每个进程都会登记在 `data/pids.json`（含 PID 与启动时间），停止/退出时移除。
- 清理在两种时机自动执行：**控制器每次启动时**（清理上次未正常关闭的进程）、**执行 `stop` 且控制器未运行时**（清理残留）。识别来源：
  1. **PID 注册表**（精确匹配，附带进程创建时间校验，防止 PID 复用误杀）；
  2. **`findProcessCommandLineKeywords`** 命令行关键字（用户显式配置）；
  3. **`healthCheckPort`** 端口匹配：**默认关闭**，仅监听端口的未知进程只记录警告不会被杀；对需要按端口清理的进程（例如进程可能不是由本控制器启动的），可显式设置 `cleanupByPort: true` 恢复按端口清理。
- 非本控制器启动的进程：注册表中没有记录，需通过 `findProcessCommandLineKeywords` 或 `cleanupByPort: true` 才能被清理；两者都未配置时无法识别，清理会跳过。
- 端口/关键字来源的进程只终止单个进程本身，不连带其子进程；仅注册表来源按整棵进程树终止。
- 清理与控制器共用文件锁：控制器运行期间拒绝并发清理，防止误杀正在管理的进程。
- Windows 下被管子进程以 `DETACHED_PROCESS` 方式启动（脱离控制器控制台），用户按 Ctrl+C 不会把信号直接广播给子进程；Unix 下子进程运行于独立进程组，行为一致。

### 间接启动（cmd /c、sh -c、脚本）

- 支持通过 `cmd /c xxx`、`sh -c 'xxx'`、批处理、Shell 脚本等包装器间接启动进程。停止时按整棵进程树终止（Windows：`taskkill /T`；Unix：进程组信号），清理遗留进程时同样按进程树终止。
- **包装器必须等待目标进程退出**（`cmd /c` 默认等待）。不要使用 `cmd /c start xxx`（不带 `/wait`）这类“启动后立即退出”的写法：包装器会立刻以退出码 0 退出，控制器将其视为正常退出，实际目标进程将脱离管理。
- 退出码由包装器透传（如 `cmd /c` 返回目标进程的退出码），崩溃/正常退出判定依然准确。
- PID 注册表记录的是直接子进程（包装器）的 PID；可见控制台模式（`visibleConsole: true`）本身通过 `cmd /c start /wait` 实现，控制器会另外识别并监控真实子进程。

### 信号处理

- 第一次 Ctrl+C / SIGTERM：停止自动重启与所有进程后退出（停止顺序为优先级逆序）。
- 再次收到信号：强制立即退出。

## 项目结构

```
procctl/
├── main.go                 # 薄入口：参数解析与运维操作分发
├── internal/               # 内部实现（不对外暴露为库 API）
│   ├── app/                # 控制器运行期：实例锁、进程编排、状态文件、控制文件、日志
│   │   ├── runtime.go      # 运行流程（RunController / ControllerRuntime / 信号处理）
│   │   ├── status.go       # 状态快照与状态文件（StatusWriter / status.json）
│   │   ├── control_loop.go # 控制文件监听（shutdown / stop-all / start / stop / restart）
│   │   ├── logging.go      # 滚动日志 + 日志初始化
│   │   ├── logging_test.go # 滚动日志测试
│   │   └── status_test.go  # 状态文件测试
│   ├── control/            # 运维操作：start/stop/status/restart（状态文件 + 控制文件协作）
│   │   ├── ops.go
│   │   └── ops_test.go
│   ├── platform/           # 平台相关：守护进程脱离会话启动（Windows DETACHED / Unix setsid）
│   │   ├── detach_windows.go
│   │   └── detach_unix.go
│   └── service/            # 开机自启服务：服务名生成、Windows 服务、Linux systemd
│       ├── name.go
│       ├── name_test.go
│       ├── service_windows.go
│       └── service_linux.go
├── config/                 # 配置模型、YAML 加载、占位符解析、校验
├── model/                  # 进程状态与受管进程状态机、平台 PID 存活检测
├── process/                # 进程管理器、健康检查、自动重启、清理、PID 注册表、进程树终止
├── cli/                    # 交互式命令（help/status/start/stop/stop-all/...）
├── example/                # 示例服务（console_service / test_port_service）
├── scripts/                # 产品一键启停脚本模板（bat + sh）
└── processes.yml           # 示例配置
```

## 作为产品部署（一台机器多个产品）

控制器的工作目录、数据目录、日志目录都相对于**当前目录**，天然支持一台机器上多个产品各自独立运行：每个产品一个目录、一份配置、一个控制器实例，互不干扰（文件锁按目录隔离）。

### 产品目录约定

```
D:/products/
├── productA/                     # 产品 A 根目录
│   ├── procctl.exe               # 控制器（随产品分发，也可用 PATH 中的全局 procctl）
│   ├── processes.yml             # 产品 A 的进程配置
│   ├── start.bat / start.sh      # 一键启动（scripts/ 目录提供模板）
│   ├── stop.bat  / stop.sh       # 一键停止
│   ├── status.bat / status.sh    # 状态查询
│   ├── restart.bat / restart.sh  # 重启
│   ├── apps/                     # 被管理的业务程序
│   ├── data/                     # 锁、PID 注册表、状态文件（自动生成）
│   └── logs/                     # 控制器日志（自动生成）
└── productB/
    └── ...                       # 同上，完全独立
```

脚本模板见本仓库 `scripts/` 目录（Windows `.bat` 与 Linux `.sh`），复制到产品根目录即可。脚本会自动定位同目录的 `procctl`，找不到时回退到 PATH。

### 产品启停流程

**启动**（`start.bat` / `./start.sh`）：

1. 检查控制器是否已在运行（状态文件新鲜且 PID 存活），是则直接显示状态；
2. 以脱离终端的方式拉起守护进程；
3. 守护进程：获取实例锁 → 清理上次残留进程 → 按依赖/优先级启动各进程 → 每 5 秒刷新状态文件；
4. 启动命令轮询状态文件，待阶段变为 RUNNING（进程启动完成）后打印各进程 PID 并返回；超时/配置错误时给出明确提示。

**停止**（`stop.bat` / `./stop.sh`）：

1. 读取状态文件：控制器未运行则直接执行遗留进程清理并返回（幂等终态）；
2. 控制器在运行时写入 `shutdown` 控制命令；
3. 守护进程：停止自动重启服务（等待执行中的重启任务结束）→ 按优先级逆序停止各进程（优雅关闭命令 → 等待 → 进程树终止）→ 写最终状态（STOPPED）→ 退出并释放锁；
4. 停止命令等待控制器退出后返回；超时可用 `--force` 强杀并兜底清理。

> 注意：不要直接杀控制器进程来完成“停止”，那样被管进程会成为孤儿（虽然下次启动或再次执行 `stop` 时可依据 PID 注册表清理）。标准做法是使用 `stop`。

### 开机自启

在**产品根目录**执行 `install`，即可注册控制器开机自启。服务名由目录名生成：`procctl-<目录名清理后>`，因此不同产品目录互不冲突。

**Windows**

```powershell
# 以管理员身份在 PowerShell 中执行
D:\products\productA\procctl.exe install

# 查看/启动/停止服务
sc query procctl-producta
net start procctl-producta
net stop procctl-producta

# 卸载
D:\products\productA\procctl.exe uninstall
```

Windows 服务以 `Automatic` 启动类型运行，内部使用 `--service --workdir <产品目录> --config <配置>`，服务停止时走优雅关闭流程（等待启动完成、停止自动重启、按优先级逆序停进程）。

**Linux**

```bash
# 需要 root
cd /opt/products/productA
sudo ./procctl install

# 查看/启动/停止服务
systemctl status procctl-producta
sudo systemctl start procctl-producta
sudo systemctl stop procctl-producta

# 卸载
sudo ./procctl uninstall
```

Linux 下 `install` 会生成 `/etc/systemd/system/procctl-<产品目录>.service`，unit 内部以 `procctl <config> --daemon` 前台运行，并由 systemd 的 `Restart=on-failure` 守护控制器。

> 开机自启的服务名仅基于产品目录名。同一台机器上的多个产品应使用不同目录名；同名目录会导致服务名冲突。

