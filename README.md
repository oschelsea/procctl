# procctl

`procctl` 是一个跨平台的本机进程控制器，支持依赖编排、健康检查、自动重启、优雅关闭、遗留进程清理、状态快照和 Windows Service/systemd 部署。

运行时采用单进程 Supervisor actor：每个受管进程的状态只由一个串行事件循环修改，退出、健康检查和定时器事件均携带 generation/token，过期异步结果不能覆盖新进程状态。Controller 只负责依赖 DAG 和全局生命周期，不直接修改单进程状态。

## 快速开始

```bash
# Windows：构建控制器和示例服务
go build -o procctl.exe ./
go build -o example/console_service.exe ./example/console_service
go build -o example/test_port_service.exe ./example/test_port_service

# Linux/macOS：构建控制器和示例服务
go build -o procctl ./
go build -o example/console_service ./example/console_service
go build -o example/test_port_service ./example/test_port_service

# 后台启动、查询、停止和重启
./procctl start processes.yml
./procctl status
./procctl stop
./procctl restart processes.yml

# 前台交互模式
./procctl processes.yml

# 前台守护模式（不进入 Shell，stdout/stderr 仍输出到终端，便于调试）
./procctl processes.yml --daemon
```

Windows 使用 `procctl.exe`。仓库的 `scripts/` 目录提供可复制到产品目录的一键启停脚本。

## 配置

配置采用 `version: 2` 的嵌套格式。duration 可写成 Go 时长字符串（如 `750ms`、`10s`、`5m`），也可写整数毫秒。相对路径统一以 YAML 文件所在目录为基准。

```yaml
version: 2
processes:
  - name: webapp
    displayName: Web 应用
    enabled: true
    autoStart: true
    priority: 20
    dependencies: [database]

    exec:
      command: java
      args: [-jar, "webapp-${LATEST_SEMANTIC_VERSION}.jar"]
      workingDirectory: ./apps/webapp
      environment:
        NODE_ENV: production
      visibleConsole: false

    restart:
      policy: on-failure # never | on-failure | always
      maxAttempts: 20 # -1 表示无限重试
      initialDelay: 1s
      maxDelay: 5m
      multiplier: 2
      jitter: 0.2 # ±20%，范围 [0, 1)
      resetAfter: 1h

    health:
      type: http # disabled | tcp | http
      address: 127.0.0.1:8080
      path: /health
      initialDelay: 5s
      interval: 10s
      timeout: 3s
      failureThreshold: 3

    shutdown:
      command: curl
      args: [-X, POST, http://127.0.0.1:8080/shutdown]
      timeout: 10s

    output:
      redirect: true
      stdoutFile: logs/stdout.log
      stderrFile: logs/stderr.log
      redirectErrorToStdout: false

    cleanup:
      commandLineKeywords: [webapp]
      byPort: false
```

完整示例见 [processes.yml](./processes.yml)。配置会严格拒绝未知字段，避免拼写错误被静默忽略。

### 占位符

字符串支持 `${key}` 和 `${key:default}`，解析顺序为环境变量、内置变量、默认值。内置变量包括 `user.dir`、`user.home`、`file.separator`、`path.separator`。

`${LATEST_SEMANTIC_VERSION}` 会在进程工作目录中选择最大语义版本文件，可用于命令、参数、工作目录、环境变量、关闭命令及输出路径。注释中的占位符不会被解析。

进程还可通过 `<NAME>_ENABLED` 环境变量覆盖启用状态，例如 `web-app` 对应 `WEB_APP_ENABLED`。

## 并发与生命周期语义

每个进程只有一个 Supervisor 拥有以下状态：

- `STOPPED`：期望关闭且没有进程实例。
- `WAITING_DEPENDENCY`：已要求启动，正在等待依赖就绪。
- `STARTING`：实例已启动，尚未通过首次健康检查。
- `RUNNING`：实例运行且健康条件满足。
- `STOPPING`：终止已发起，等待唯一的 `Wait` 退出事件确认。
- `STOP_FAILED`：终止失败或等待退出确认超时；PID 记录和实例所有权不会被提前丢弃。
- `BACKOFF`：崩溃后等待退避重启。
- `FAILED`：启动、依赖或重试预算耗尽。

期望状态独立表示为 `UP`/`DOWN`，健康状态为 `DISABLED`、`UNKNOWN`、`HEALTHY`、`UNHEALTHY`。

关键保证：

- 每个实例只有一个 goroutine 调用 `Wait`，进程退出事件是停止成功的唯一依据。
- 每次启动递增 generation；旧实例的退出和健康结果会被丢弃。
- 每次健康检查、重启和停止操作使用独立 token；即使底层探测不及时响应 context，取消后的结果也不能回写状态。
- 手动 `stop` 会取消退避和健康检查，并覆盖尚未完成的 `start`/`restart`。
- 启动按依赖层级并行；某层依赖未就绪时，下游不会启动。关闭按拓扑逆序执行。
- Controller 操作使用全局串行门，关闭开始后拒绝新的启动和重启。

## 自动重启

`on-failure` 仅在非零退出或健康检查达到失败阈值时重启；`always` 也重启退出码 0；`never` 不自动重启。

这里的“失败”以 **procctl 实际等待的受管进程的退出结果** 为准，不等同于用户是否手动关闭了某个窗口：

- 控制器没有发起 `stop`，但受管进程结束时，会先记录为“非预期退出”；随后再按退出码决定是否重启。因而“非预期退出，退出码 0，不重启”是可能且符合 `on-failure` 语义的组合。
- 退出码非 `0`（包括被强制终止后由操作系统报告的异常退出）会触发重启；健康检查连续失败达到 `failureThreshold` 也会触发重启流程。
- 控制器已收到 `stop` 或正在执行关闭流程时，进程退出属于计划停止，不会因为退出码而自动重启。
- `on-failure` 判断的是实际观测到的退出码，不是“关闭窗口”“结束任务”等操作名称。排障时应以日志中的 `exitCode` 为准。

### 强制终止、cmd 包装与操作系统差异

Windows 上，`visibleConsole: true` 会通过 `cmd /d /c start /wait` 创建可见控制台。因此 procctl 等待的是外层 `cmd`，实际服务（如 `java.exe`）是由该包装命令启动的子进程。关闭可见终端、结束 `cmd.exe` 或结束子进程时，外层 `cmd` 最终返回的退出码取决于 Windows 和应用自身的处理方式：

- 在任务管理器中结束实际服务进程（例如 `java.exe`）通常会让 `start /wait` 返回非零，因而 `on-failure` 会重启；但仍应以记录的 `exitCode` 为准。
- 点击控制台窗口右上角关闭，不等价于 procctl 的 `stop`。应用或包装层可能自行完成清理并返回 `0`；此时控制器会将其记为非预期退出，但 `on-failure` 不会重启。
- 若结束的是外层 `cmd.exe`，实际子进程是否也终止以及返回什么退出码并不可靠；可能造成退出码为 `0`，或留下未受控的子进程。不要用这种方式验证重启逻辑。
- 对 `visibleConsole: true` 的 `.cmd`/`.bat` 命令，procctl 会在外层包装命令末尾追加失败哨兵，避免批处理在外部关闭时错误返回 `0`。这也意味着批处理脚本一旦返回到该包装层，会被视为失败；它适用于应持续运行的服务脚本，而不适用于“正常执行完即退出”的批处理任务。

Linux/macOS 不会因 `visibleConsole` 自动套 `cmd`，通常直接等待配置的 `exec.command`。`kill -KILL <PID>`（`SIGKILL`）会被视为失败并触发 `on-failure` 重启；`kill -TERM <PID>` 则取决于应用处理信号后的退出结果，应用若捕获信号并以 `0` 退出，`on-failure` 不会重启。若在任意平台自行把命令配置为 `cmd /c ...`、`sh -c ...` 等 shell 包装，以上“以包装层退出码为准”的规则同样适用；应尽量直接配置真实服务可执行文件。

需要确保任何退出后都重新拉起时使用 `always`；需要有序停止或重启时使用 `procctl stop` / `procctl restart`，不要关闭控制台或从任务管理器结束包装进程。

第 `n` 次重试的基础延迟为：

```text
min(maxDelay, initialDelay × multiplier^(n-1))
```

随后应用 `±jitter` 随机扰动，降低多个进程同时崩溃时的重启惊群。实例稳定运行达到 `resetAfter` 后重试计数归零。手动 `start`/`restart` 也会重置计数。

## 控制与状态

后台守护（`procctl start` 拉起）与前台守护（`--daemon`）是同一运行模式，都通过本机 RPC 接收命令：

- Linux/Unix：数据目录下权限为 `0600` 的 Unix socket。
- Windows：仅 SYSTEM、Administrators 和当前所有者可访问的 named pipe。

前台交互模式（不带参数）不启动 RPC 服务，交互命令直接在进程内执行。CLI 的 `start`、`stop`、`restart`、`status` 以 RPC 为权威通道。每个连接只承载一个 JSON 请求/响应；`status.json` 仅作为外部监控和 RPC 不可用时的最后快照，不再承担控制职责。

`status.json` 的 `schemaVersion` 为 `2`，包含 Controller 状态及每个进程的 phase、desired state、health、PID、generation、重启次数、下次重启时间、最后退出和最后错误。状态写入协程可等待关闭，最终 `STOPPED` 快照不会被周期写入覆盖。

数据目录默认是 `data/`，可用 `DATA_DIR` 环境变量修改：

- `.procctl.lock`：单实例和离线清理互斥锁。
- `pids.json`：PID、generation、Controller 实例 ID 和命令指纹。
- `status.json`：schema 2 监控快照。
- Unix 下的 `procctl.sock`：本机 RPC 端点。

## 遗留进程清理

Controller 启动前以及离线执行 `stop` 时会清理上次异常退出留下的进程：

1. 优先使用 PID 注册表，并校验创建时间和命令指纹，降低 PID 复用误杀风险。
2. 可使用显式配置的 `cleanup.commandLineKeywords` 兜底。
3. 端口匹配默认只告警；只有显式设置 `cleanup.byPort: true` 才允许按端口终止。

注册表来源按整棵进程树终止；关键字或端口来源默认只终止匹配进程。无法验证进程创建时间时会选择跳过，而不是信任可能已复用的 PID。遗留进程不会被新 Controller 收养，而是验证、终止后按正常生命周期重新启动。

## 优雅关闭与进程树

若配置 `shutdown.command`，Supervisor 会先执行它并等待 `shutdown.timeout`；目标仍存活时再终止进程树。Windows 使用 `taskkill /T` 后必要时 `/F`，Unix 使用独立进程组的 `SIGTERM`/`SIGKILL`。

停止只有在 `Wait` 确认实例退出后才进入 `STOPPED`。终止调用报错或确认超时会进入 `STOP_FAILED` 并保留 PID 注册记录，避免“状态显示已停止但进程仍运行”。

## CLI 与服务

运行模式有三种：

- `procctl [config.yml]`：前台交互模式，进入 Shell 手动控制。
- `procctl [config.yml] --daemon`：前台守护模式，不进入 Shell，启动 RPC 服务；`procctl start` 与 Linux systemd 服务同样以此模式运行。手动前台运行时 stdout/stderr 保留在终端，便于调试。
- `procctl start [config.yml]`：后台拉起守护进程并等待就绪，日常推荐。

两种前台模式共享同一套控制器核心（进程编排、依赖、健康检查、自动重启、优雅关闭与状态快照），差异仅在入口形态与外部控制通道：

| 维度 | 前台交互模式 | 前台守护模式（`--daemon`） |
| --- | --- | --- |
| 交互 Shell | 有，命令在进程内直接执行 | 无 |
| 本机 RPC 服务 | 不启动，外部 `start`/`stop`/`status`/`restart` 无法连接 | 启动，外部命令可用 |
| 主动退出 | `exit`/`quit` 或 stdin 关闭 | RPC `shutdown` 请求 |
| 典型用途 | 手动观察与逐进程控制 | 前台观察输出、调试 |

两种前台模式收到首个 `SIGINT`/`SIGTERM` 都会优雅关闭，再次收到信号则强制退出。

```text
procctl start [config.yml]
procctl stop [config.yml] [--force]
procctl status
procctl restart [config.yml] [--force]
procctl [config.yml]              # 前台交互模式
procctl [config.yml] --daemon     # 前台守护模式
procctl install | uninstall
```

`[config.yml]` 是配置文件路径的占位符，可省略：省略时默认加载当前目录下的 `processes.yml`，不存在则回退到 `config.yml`。仓库根目录自带 `processes.yml`，因此快速开始中 `./procctl processes.yml` 与省略参数等价。

交互模式在 Shell 内支持 `status [name]`、`list`、`start <name>`、`stop <name>`、`restart <name>`、`stop-all`、`exit`/`quit`。

在管理员/root 权限下运行 `install`：Windows 注册 Automatic Windows Service，Linux 安装并 enable `procctl-<目录名>.service`。一台机器部署多个产品时，每个产品应使用独立目录、配置、数据目录和服务名（注意服务名由根目录最后一级目录名生成，安装前会检查重名冲突，不同父路径下的同名目录也会映射为同一服务名）。

`stop --force` 只会在确认目标 PID 的可执行文件与当前 `procctl` 相同后强制终止 Controller，随后持有实例锁执行遗留进程清理。

## 日志与环境变量

日志同时写入 stderr 和 `logs/procctl.log`（目录由 `LOGGING_DIR` 指定），单文件 32 MiB，最多保留 20 个归档。后台守护（`start` 拉起）分离会话并丢弃 stdout/stderr，应通过日志文件或 systemd journal 排查；手动前台运行 `--daemon` 时 stderr 仍输出到终端，便于调试。

以下均为进程环境变量，在启动 `procctl` 前设置，启动时读取一次；`start` 拉起的守护进程会继承当前环境：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `DATA_DIR` | `data` | 数据目录（锁、PID、状态与 RPC 端点），相对路径基于工作目录 |
| `LOGGING_DIR` | `logs` | 日志目录，日志文件为 `procctl.log` |
| `LOG_LEVEL` | `info` | 日志级别：`debug`、`info`、`warn`、`error`（大小写不敏感） |
| `NO_COLOR` | 未设置 | 设为非空值时禁用控制台日志 ANSI 颜色输出 |
| `<NAME>_ENABLED` | YAML 值 | 覆盖单进程启用状态，取值 `true`/`false`/`1`/`0`，无效时回退 YAML |

```text
# PowerShell
$env:DATA_DIR = 'D:\app\data'; $env:LOGGING_DIR = 'D:\app\logs'; $env:LOG_LEVEL = 'debug'

# CMD
set DATA_DIR=D:\app\data

# bash
export DATA_DIR=/srv/app/data LOG_LEVEL=debug
./procctl start processes.yml
```

`<NAME>_ENABLED` 的命名规则见「占位符」一节。Windows 服务模式固定使用产品目录下的 `data/`，不读取 `DATA_DIR`；systemd 服务如需设置环境变量，应在 unit 的 `Environment=` 中配置。

## 开发与验证

```bash
go test ./...
go vet ./...
go test ./process -count=5
```

主要目录：

```text
config/             YAML DTO、严格解析与运行时 ProcessSpec
process/            Controller、ProcessSupervisor、Runner、Prober、清理和 PID 注册表
internal/localrpc/  Unix socket / Windows named pipe RPC
internal/app/       运行期、状态快照、RPC handler 和日志
internal/control/   start/stop/status/restart 外部命令
cli/                前台交互 Shell
```
