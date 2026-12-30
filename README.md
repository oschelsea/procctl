# procctl

`procctl` 是一个跨平台的本机进程控制器，支持依赖编排、健康检查、自动重启、优雅关闭、遗留进程清理、状态快照和 Windows Service/systemd 部署。

运行时采用单进程 Supervisor actor：每个受管进程的状态只由一个串行事件循环修改，退出、健康检查和定时器事件均携带 generation/token，过期异步结果不能覆盖新进程状态。Controller 只负责依赖 DAG 和全局生命周期，不直接修改单进程状态。

## 快速开始

```bash
# 构建控制器：Windows 用第一条，Linux/macOS 用第二条
go build -o procctl.exe ./
go build -o procctl ./

# 构建示例服务。各平台都输出为 .exe，与示例配置 processes.yml 中的命令一致
go build -o example/console_service.exe ./example/console_service
go build -o example/test_port_service.exe ./example/test_port_service

# 后台启动、查询、停止和重启
./procctl start processes.yml
./procctl status
./procctl stop
./procctl restart processes.yml

# 控制器保持运行，只操作单个受管进程
./procctl ctl status
./procctl ctl restart <进程名>

# 改完配置后重新加载：只处理新增、删除或有变化的进程
./procctl reload

# 前台交互模式
./procctl processes.yml

# 前台守护模式（不进入 Shell，stdout/stderr 仍输出到终端，便于调试）
./procctl processes.yml --daemon
```

Windows 使用 `procctl.exe`。仓库的 `scripts/` 目录提供可复制到产品目录的一键启停脚本。

## 配置

配置采用 `version: 2` 的嵌套格式，一个文件只能包含一个 YAML 文档：`---` 之后还有内容时报错，而不是忽略写在那里的进程。整数字段（如 `maxAttempts`）不接受小数。duration 可写成 Go 时长字符串（如 `750ms`、`10s`、`5m`），也可写整数毫秒。相对路径统一以 YAML 文件所在目录为基准。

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
      startPeriod: 0s # 启动宽限期，0 表示不启用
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
      maxSize: 100MB # 启动实例时文件已达到该大小则先归档，0 表示不归档
      maxBackups: 5 # 每个输出文件保留的归档数

    cleanup:
      commandLineKeywords: [webapp]
      byPort: false
```

完整示例见 [processes.yml](./processes.yml)。配置会严格拒绝未知字段，避免拼写错误被静默忽略。

`exec.command` 与 `shutdown.command` 的查找规则：绝对路径原样使用；否则先看进程的工作目录（`exec.workingDirectory`）下有没有这个文件，有就使用它，没有再交给操作系统按 `PATH` 查找。Windows 上可以省略扩展名：`command: server` 指工作目录下的 `server.exe`，`command: run` 指 `run.cmd`，按 `PATHEXT` 的顺序补全，是否使用可见控制台都一样；工作目录下同时有补全后的文件和同名的无扩展名文件（例如随产品一起发布的 Unix 脚本）时使用前者。因此工作目录下若有与系统命令同名的程序（如 `java.cmd`），配置里的 `command: java` 指的是它，而不是 `PATH` 上的那个。

`priority` 只是同一依赖层级内的排序键：数值小的排在前面，影响的是启动日志和编排结果的顺序。同一层级的进程并行启动，`priority` 不保证先后，更不会等前一个就绪；需要“A 就绪后再启动 B”时必须用 `dependencies` 声明。

健康检查的时间参数：

- `initialDelay`：实例启动后等待多久开始第一次探测。
- `interval` / `timeout`：两次探测的间隔，以及单次探测的超时。
- `failureThreshold`：连续失败多少次判定为 `UNHEALTHY`。
- HTTP 探测以状态行为准：以 `HTTP/` 开头且状态码为 `2xx` 才算成功，端口上是另一种协议的服务时按失败处理。状态行还没收完连接就超时或被重置的，按探测失败处理并报告实际的网络错误，不会拿半截内容判定。
- `startPeriod`：启动宽限期，默认 `0`（不启用）。实例启动后的这段时间内，只要还没有通过过一次健康检查，探测失败就不计入 `failureThreshold`，也就不会因为启动慢被判定为不健康而重启；期间一旦探测成功立即就绪，此后的失败照常计数。宽限期结束仍未就绪的，从那时起按 `failureThreshold` 计数。启动耗时长或波动大的服务（JVM、需要预热缓存等）应配置它，而不是放大 `initialDelay`（会推迟快速启动时的就绪）或 `failureThreshold`（会拖慢运行期故障的发现）。

进程输出文件（`output.redirect: true`）：

- `stdoutFile` / `stderrFile` 由受管进程直接持有并以追加方式写入，控制器不经手输出内容，因此控制器重启或崩溃不影响受管进程继续写输出。
- `maxSize`：归档阈值，默认 `0`（不归档，文件一直追加）。可写字节数，或带单位的大小（`512KB`、`100MB`、`2GB`，按 1024 进位）。
- `maxBackups`：每个输出文件保留的归档数，默认 `5`；设置了 `maxSize` 时至少为 `1`。
- 归档只发生在**启动实例时**：文件已达到 `maxSize` 就先改名归档（`stdout.log` → `stdout.1.log`，原有归档依次后移，超出 `maxBackups` 的最旧一份被删除），再写新文件。运行期间文件被进程占用，不会滚动，长期不重启的实例其输出文件可以超过 `maxSize`。需要在运行中或按时间滚动时，应由应用自己的日志框架负责。
- 每个输出文件只应由一个进程使用。多个进程写入同一个文件、且其中有进程设置了 `maxSize` 时，归档不可靠：Windows 上会因为文件仍被占用而失败，其他系统上另一个进程会继续写入已归档的文件。
- 以下写法不影响启动，但输出不会像看上去那样保存，加载配置时会输出 WARN：没有设置 `redirect: true` 却写了输出文件或 `maxSize`；设置了 `redirect: true` 却没有指定任何文件（输出被丢弃）；`redirectErrorToStdout: true` 时的 `stderrFile`；Windows 上 `visibleConsole: true` 的进程（输出显示在它自己的窗口中）；以及上一条中的共用文件。
- 归档失败（例如文件被其他程序占用）只记录 WARN，实例照常启动并继续向原文件追加；已有归档不会因为反复失败而减少。归档途中当前文件会短暂改名为 `<文件名>.rotating`，归档被中断时留下的该文件在下次归档时一并处理。

### 占位符

字符串支持 `${key}` 和 `${key:default}`，解析顺序为环境变量、内置变量、默认值。默认值中不能再使用占位符，写成 `${A:${B}}` 会报错。内置变量包括 `user.dir`、`user.home`、`file.separator`、`path.separator`。

`${LATEST_SEMANTIC_VERSION}` 会在进程工作目录中选择最大语义版本文件，可用于命令、参数、工作目录、环境变量和关闭命令。它匹配的是已经存在的条目：工作目录匹配目录，其余各处匹配文件；符号链接和目录联接按它指向的目标判断，目标已不存在的忽略。因此它只能出现在路径的最后一段（`lib/app-${LATEST_SEMANTIC_VERSION}.jar` 可以，`app-${LATEST_SEMANTIC_VERSION}/bin/server` 不行），也不适合用在输出文件名中。没有匹配时保留原文。版本号按数值比较，替换时使用文件名中的原文（`app-2024.01.15.jar` 的前导零会保留）。注释中的占位符不会被解析。

列表（如 `args`）中的占位符解析为空时仍保留为一个空字符串元素；其他字段解析为空等同于未配置，取默认值，带不带引号都一样。直接在列表里留一个没有值的项（只有 `-`）会报错，需要空字符串时写成 `""`。

占位符在加载配置时解析：控制器启动时一次，之后每次 `procctl reload` 重新解析一次。放入新版本文件后执行 `reload`，引用 `${LATEST_SEMANTIC_VERSION}` 的进程会被识别为配置有变化并按新版本重启。

进程还可通过 `<NAME>_ENABLED` 环境变量覆盖启用状态，例如 `web-app` 对应 `WEB_APP_ENABLED`。

## 并发与生命周期语义

每个进程只有一个 Supervisor 拥有以下状态：

- `STOPPED`：期望关闭且没有进程实例。
- `WAITING_DEPENDENCY`：已要求启动，正在等待依赖就绪。
- `STARTING`：实例已启动，尚未通过首次健康检查。
- `RUNNING`：实例运行且健康条件满足。
- `STOPPING`：终止已发起，等待唯一的 `Wait` 退出事件确认；主进程已退出、它启动的进程还在收尾时也显示为该状态。
- `STOP_FAILED`：终止失败或等待退出确认超时；PID 记录和实例所有权不会被提前丢弃。
- `BACKOFF`：崩溃后等待退避重启。
- `FAILED`：启动、依赖或重试预算耗尽。

期望状态独立表示为 `UP`/`DOWN`，健康状态为 `DISABLED`、`UNKNOWN`、`HEALTHY`、`UNHEALTHY`：

- `UNKNOWN`：实例启动后尚未通过过一次健康检查。配置了 `health.startPeriod` 时，宽限期内的探测失败不计数，实例保持 `STARTING`/`UNKNOWN`。
- `HEALTHY`：最近一次成功之后，连续失败次数未达到 `failureThreshold`。单次探测失败不会改变健康状态和就绪判定，失败原因记录在 `lastError` 中，下一次成功后清除。
- `UNHEALTHY`：连续失败达到 `failureThreshold`。`on-failure`/`always` 随即进入重启流程；`never` 保持运行并继续探测，恢复后回到 `HEALTHY`。

关键保证：

- 每个实例只有一个 goroutine 调用 `Wait`，主进程的退出只以该事件为准；停止还要等它启动的进程也退出才算完成。
- 每次启动递增 generation；旧实例的退出和健康结果会被丢弃。
- 每次健康检查、重启和停止操作使用独立 token；即使底层探测不及时响应 context，取消后的结果也不能回写状态。
- 手动 `stop` 会取消退避和健康检查，并覆盖尚未完成的 `start`/`restart`。
- 启动按依赖层级并行；某层依赖未就绪时，下游不会启动。关闭按拓扑逆序执行。
- 启动编排一定会收敛：进程持续退避超过 3 分钟，或 `never` 策略的进程健康检查达到失败阈值（进程保持运行并继续探测），都按未就绪处理，其下游标记为 `FAILED`。
- 关闭请求（信号、RPC `shutdown`、服务停止）会立即取消仍在等待就绪的启动，包括启动编排、单个进程的 `start`/`restart` 和重载的启动阶段，不必等待进程就绪。
- 关闭请求同样会接管进行中的停止：`ctl stop`、`ctl stop-all` 和重载的停止阶段立即返回“控制器正在关闭”，已经发出的停止不中断，仍按 `shutdown.timeout` 优雅退出，由关闭流程按依赖顺序接着完成。重载在停止阶段被中止时新配置不生效。
- 关闭开始后不会再有新实例启动，包括已在进行的重启、到期的退避重试和崩溃后的自动重启。
- 重启没能终止旧实例（`STOP_FAILED`）时，只要期望状态仍是 `UP`，该实例之后退出——不论退出码——就会完成这次重启，健康检查触发的和手动执行的都一样；期间手动 `stop` 过的，以及 `never` 策略的进程除外。
- Controller 操作使用全局串行门：手动 `stop` 也要等正在进行的操作（启动编排、重载、另一个进程的启停）结束才执行，等待时间计入命令的超时。关闭开始后拒绝新的启动和重启。
- 用完了时限的 `ctl stop-all` 会列出每一个还没停下来的进程，包括正在退避、稍后会自行重启的，以及主进程已退出但仍留有子进程的。

## 自动重启

`on-failure` 仅在非零退出或健康检查达到失败阈值时重启；`always` 也重启退出码 0；`never` 不自动重启。

这里的“失败”以 **procctl 实际等待的受管进程的退出结果** 为准，不等同于用户是否手动关闭了某个窗口：

- 控制器没有发起 `stop`，但受管进程结束时，会先记录为“非预期退出”；随后再按退出码决定是否重启。因而“非预期退出，退出码 0，不重启”是可能且符合 `on-failure` 语义的组合。
- 退出码非 `0`（包括被强制终止后由操作系统报告的异常退出）会触发重启；健康检查连续失败达到 `failureThreshold` 也会触发重启流程。
- 控制器已收到 `stop` 或正在执行关闭流程时，进程退出属于计划停止，不会因为退出码而自动重启。
- `on-failure` 判断的是实际观测到的退出码，不是“关闭窗口”“结束任务”等操作名称。排障时应以日志中的 `exitCode` 为准。

### 强制终止、cmd 包装与操作系统差异

Windows 上，`visibleConsole: true` 会通过 `cmd /d /c start /wait` 创建可见控制台。因此 procctl 等待的是外层 `cmd`，实际服务（如 `java.exe`）是由该包装命令启动的子进程。外层 `cmd` 会把程序的退出码原样返回，`on-failure` 的判断与不使用可见控制台时相同：

- 在任务管理器中结束实际服务进程（例如 `java.exe`），或程序自己崩溃，退出码非零，`on-failure` 会重启。
- 点击控制台窗口右上角关闭，不等价于 procctl 的 `stop`。没有自行处理关闭事件的程序以 `0xC000013A` 结束，`on-failure` 会重启它并打开新窗口；自行完成清理并返回 `0` 的程序不会重启。要让它停下来应使用 `procctl ctl stop <name>`。
- 若结束的是外层 `cmd.exe`，实际服务会留在运行中；重新启动该进程之前会先终止它（见「主进程自行退出后留下的子进程」）。是否重启取决于结束它的工具给出的退出码，不要用这种方式验证重启逻辑。
- 命令不存在时直接报告启动失败，与不使用可见控制台时相同。
- 无论是否使用可见控制台，脚本用 `%*` 转交给程序的参数都与配置一致：`&`、`|`、`^`、`%NAME%` 等不会被 `cmd` 解释，命令写成相对路径或省略扩展名时也一样。
- 对 `visibleConsole: true` 的 `.cmd`/`.bat` 命令，procctl 会在外层包装命令末尾追加失败哨兵，避免批处理在外部关闭时错误返回 `0`。这也意味着批处理脚本一旦返回到该包装层，会被视为失败；它适用于应持续运行的服务脚本，而不适用于“正常执行完即退出”的批处理任务。

Linux/macOS 不会因 `visibleConsole` 自动套 `cmd`，通常直接等待配置的 `exec.command`。`kill -KILL <PID>`（`SIGKILL`）会被视为失败并触发 `on-failure` 重启；`kill -TERM <PID>` 则取决于应用处理信号后的退出结果，应用若捕获信号并以 `0` 退出，`on-failure` 不会重启。若在任意平台自行把命令配置为 `cmd /c ...`、`sh -c ...` 等 shell 包装，以上“以包装层退出码为准”的规则同样适用；应尽量直接配置真实服务可执行文件。

需要确保任何退出后都重新拉起时使用 `always`；需要有序停止或重启时使用 `procctl stop` / `procctl restart`，不要关闭控制台或从任务管理器结束包装进程。

第 `n` 次重试的基础延迟为：

```text
min(maxDelay, initialDelay × multiplier^(n-1))
```

随后应用 `±jitter` 随机扰动，降低多个进程同时崩溃时的重启惊群。实例稳定运行达到 `resetAfter` 后重试计数归零。手动 `start`/`restart` 也会重置计数。

### 主进程自行退出后留下的子进程

受管进程（主进程）不是被控制器停止、而是自己退出或崩溃时，它启动的子进程不会跟着结束。控制器的处理是：

- 主进程退出时记下仍在运行的子进程（PID 和创建时间），输出 WARN 日志并写入 `pids.json`。此时**不终止**它们：“启动脚本拉起服务后自己结束”是常见用法，被留下的正是真实服务。
- **再次启动该进程之前**（自动重启、手动 `start`/`restart`、重载后重新启动）先终止这些残留进程，再启动新实例，避免旧的子进程占着端口和文件导致新实例反复启动失败。终止通常立即完成；残留进程不响应时约 2 秒后强制终止。
- **停止该进程时**（`stop`/`ctl stop <name>`、`stop-all`、关闭控制器）把它们一并停掉，与停止一个运行中的实例同等对待：配置了 `shutdown.command` 就先执行它并在 `shutdown.timeout` 内等待它们退出，否则发送终止信号后等待 `shutdown.timeout`，到期仍存活的强制终止。期间进程状态显示为 `STOPPING`。有残留进程未能终止时这次停止报错，记录保留，再次停止或下次启动时继续处理。
- 既没有再次启动、也没有被停止时（`never` 策略、`on-failure` 下以退出码 `0` 结束、重试次数用尽），残留进程保持运行。
- 控制器异常退出、来不及执行停止流程时，残留进程由控制器下次启动时（或控制器未运行时执行 `procctl stop`）的遗留进程清理按 `pids.json` 中的记录终止。但如果主进程是在控制器异常退出**之后**才退出的，没有人记下它的子进程，清理时无法识别，需要用 `cleanup.commandLineKeywords` 兜底。
- 主进程还在运行时的停止会终止整棵进程树：主进程先退出的，等它启动的进程也退出（最多约 2 秒，之后强制终止）才算停止完成，见「优雅关闭与进程树」。

识别范围：Windows 上从已退出的主进程按父子关系向下查找，中间一层进程也已经退出的（主进程 → 已退出的启动器 → 真实服务）父子关系已经断开，无法识别；Unix 上是主进程所在进程组的成员。Unix 上自行脱离进程组的子进程（`setsid`、双重 fork 的守护进程）无法识别。这些情况需要用 `cleanup.commandLineKeywords` 兜底。

## 控制与状态

后台守护（`procctl start` 拉起）与前台守护（`--daemon`）是同一运行模式，都通过本机 RPC 接收命令：

- Linux/Unix：数据目录下权限为 `0600` 的 Unix socket。
- Windows：仅 SYSTEM、Administrators 和当前所有者可访问的 named pipe。管道名可由数据目录推算，控制器未运行时本机其他用户可能抢先创建同名管道，因此命令行会先核对管道的所有者：必须是 SYSTEM、Administrators、当前用户或数据目录的所有者，否则拒绝连接。

RPC 端点只对控制器的运行身份（以及管理员/root）开放。控制器以其他用户或更高权限运行时——最常见的是登记为系统服务后由服务管理器启动——普通用户执行 `status`、`stop`、`reload`、`ctl` 等命令会得到“没有权限连接控制器的本机 RPC”的提示并以退出码 `1` 结束：这种情况不按“控制器未运行”或“失去响应”处理，`stop --force` 不会去终止它或清理受管进程，`start` 也不会再拉起一个。请以同一用户、管理员或 root 身份执行命令。

处理某条 RPC 命令时控制器内部出错（panic）不会让控制器退出：该命令收到“控制器内部错误”的应答，堆栈写入控制器日志，其余命令和受管进程不受影响。

前台交互模式（不带参数）不启动 RPC 服务，交互命令直接在进程内执行。CLI 的 `start`、`stop`、`restart`、`reload`、`status`、`ctl` 以 RPC 为权威通道。每个连接只承载一个 JSON 请求/响应；`status.json` 仅作为外部监控和 RPC 不可用时的最后快照，不再承担控制职责。

`status.json` 的 `schemaVersion` 为 `2`，包含 Controller 状态及每个进程的 phase、desired state、health、PID、generation、重启次数、下次重启时间、最后退出和最后错误。尚未发生的时间（从未启动过的进程的 `startedAt`、没有待执行重启时的 `nextRestartAt`）不会出现在 JSON 中，而不是输出 `0001-01-01T00:00:00Z` 占位。`configFile` 为绝对路径。状态写入协程可等待关闭，最终 `STOPPED` 快照不会被周期写入覆盖。

数据目录默认是 `data/`，可用 `DATA_DIR` 环境变量修改：

- `.procctl.lock`：单实例和离线清理互斥锁。
- `pids.json`：PID、操作系统报告的进程创建时间、generation、Controller 实例 ID 和命令指纹；以及主进程自行退出后留下的子进程（见「自动重启」）和正在执行的 `shutdown.command`。
- `status.json`：schema 2 监控快照。
- Unix 下的 `procctl.sock`：本机 RPC 端点。

## 遗留进程清理

Controller 启动受管进程之前以及离线执行 `stop` 时会清理上次异常退出留下的进程。清理期间本机 RPC 已经可用：`status` 可以查询，`stop` 可以让控制器停下来，启停单个进程的命令则排队等清理结束。遗留进程按各自的 `shutdown.timeout` 优雅停止，耗时较长时 `procctl start` 可能先以退出码 `4` 返回。

清理规则：

1. 优先使用 PID 注册表。启动实例时登记 PID 和操作系统报告的进程创建时间，清理时两者都一致才认定是当初启动的那个实例，以此排除 PID 复用。主进程自行退出后登记的残留子进程，以及控制器被强行结束时还没执行完的 `shutdown.command`，按同样的方式校验和终止；后者最先处理，以免它把关闭请求发给随后启动的新实例。
2. 可使用显式配置的 `cleanup.commandLineKeywords` 兜底。
3. 端口匹配默认只告警；只有显式设置 `cleanup.byPort: true` 才允许按端口终止。

注册表的身份校验不依赖可执行文件路径和命令行，因此以下情况的遗留实例同样会被清理：

- 通过脚本启动（`.sh`、`.bat`/`.cmd`），实际可执行文件是解释器。
- 遗留实例启动之后修改过 `exec.command`、参数，或 `${LATEST_SEMANTIC_VERSION}` 解析到了新版本。
- 进程已被禁用（`enabled: false`）或已从配置中删除：新 Controller 不会再接管它，上次启动的实例会在清理阶段终止。

关键字匹配的是命令行文本，而控制器及其启动链的命令行里通常带有产品目录。为避免关键字取自目录名时误伤，以下进程即使匹配也会跳过（并输出一条 INFO 日志）：控制器自身、它的祖先进程（启动脚本、调用它的 shell 等）、以及其他正在运行的 `procctl`（例如正在等待启动结果的 `procctl start`）。

一次清理中，系统进程列表和 TCP 监听表各自最多枚举一次并由所有进程配置共用，没有配置关键字或端口匹配时不做枚举。

注册表来源按整棵进程树终止；关键字或端口来源默认只终止匹配进程。两者都先请求退出（Unix 上为 `SIGTERM`，Windows 上为窗口关闭请求），无法接收请求或超过 `shutdown.timeout` 才强制终止。无法读取进程创建时间或创建时间不一致时会跳过并输出 WARN 日志（含进程名和 PID），而不是信任可能已复用的 PID。遗留进程由其他用户或以管理员身份启动、当前用户无权终止时，命令列出它们并以退出码 `1` 结束，登记保留，之后以原来的用户或管理员身份再次执行即可清理。遗留进程不会被新 Controller 收养，而是验证、终止后按正常生命周期重新启动。

旧版本写入的注册记录没有创建时间，升级后的第一次清理仍按“登记时刻与创建时间接近、命令行与当前配置一致”校验；校验不通过时同样输出 WARN 并跳过，需要手动确认和终止。

## 优雅关闭与进程树

`shutdown.timeout` 是留给实例优雅退出的总时长：

- 配置了 `shutdown.command`：Supervisor 先执行它，并在 `shutdown.timeout` 内等待实例退出；到期仍存活时发送终止信号，再保留 2 秒后强制终止。
  - 命令以非零状态结束时记录 WARN，仍按上述流程等待：有些关闭方式本来如此（例如请求发出后服务端立即断开连接）。
  - 实例已经退出而命令还没有结束时，不再等待并终止该命令，以免它误伤随后启动的新实例。
  - 命令根本无法执行（不存在、没有执行权限）时记录 WARN，不再空等，直接发送终止信号，并把 `shutdown.timeout` 的剩余时长留给信号之后的等待。
- 未配置 `shutdown.command`：直接发送终止信号，在 `shutdown.timeout` 内等待整棵进程树退出，到期才强制终止。

终止信号因平台而异：

- Unix：向独立进程组发送 `SIGTERM`，强制终止使用 `SIGKILL`。已经退出、只是没有被回收的僵尸进程（Linux）不算仍在运行。在容器中运行时，仍建议让 1 号进程负责回收孤儿进程（如 `docker run --init`），否则它们会一直占着 PID。
- Windows：`taskkill /T` 向进程树的顶层窗口发送关闭请求，GUI 程序可以收到；控制台程序通常收不到（取决于系统的控制台宿主），此时不做等待，直接 `taskkill /T /F` 强制终止。需要优雅停止 Windows 上的控制台服务时，必须配置 `shutdown.command`。`taskkill` 和 `shutdown.command` 都以无窗口方式运行，后台控制器执行它们时不会在桌面上闪出控制台窗口。

主进程退出后，进程树中残留的子进程最多再保留 2 秒就会被强制终止，它们全部退出后停止才算完成，重启也才会启动新实例；这同样适用于 `shutdown.command` 只让主进程退出的情况。有子进程未能终止时停止报错，PID 记录保留，再次停止或下次启动时继续处理。用 shell 脚本包装启动、且脚本先于真实服务退出时会受此限制；应直接配置真实可执行文件，或在脚本中用 `exec` 启动服务。

停止时实例的主进程已经自行退出、只剩它启动的进程在运行的，同样按本节的流程停止这些进程，见「主进程自行退出后留下的子进程」。

关闭整个控制器时，停止全部进程共用 2 分钟的总预算，到期后仍在运行的直接强制终止。各进程按依赖关系逐层停止，`shutdown.timeout` 要给上下游留出余量；单个进程的 `shutdown.timeout` 达到 2 分钟时，加载配置会输出 WARN。

停止只有在 `Wait` 确认主进程退出、且对它留下的子进程的收尾结束后才进入 `STOPPED`。终止调用报错或确认超时会进入 `STOP_FAILED` 并保留 PID 注册记录，避免“状态显示已停止但进程仍运行”。

## CLI 与服务

运行模式有三种：

- `procctl [config.yml]`：前台交互模式，进入 Shell 手动控制。
- `procctl [config.yml] --daemon`：前台守护模式，不进入 Shell，启动 RPC 服务；`procctl start` 与 Linux systemd 服务同样以此模式运行。手动前台运行时 stdout/stderr 保留在终端，便于调试。
- `procctl start [config.yml]`：后台拉起守护进程并等待就绪，日常推荐。

两种前台模式共享同一套控制器核心（进程编排、依赖、健康检查、自动重启、优雅关闭与状态快照），差异仅在入口形态与外部控制通道：

| 维度 | 前台交互模式 | 前台守护模式（`--daemon`） |
| --- | --- | --- |
| 交互 Shell | 有，命令在进程内直接执行 | 无 |
| 本机 RPC 服务 | 不启动，外部 `start`/`stop`/`status`/`restart`/`reload`/`ctl` 无法连接 | 启动，外部命令可用 |
| 主动退出 | `exit`/`quit` 或 stdin 关闭 | RPC `shutdown` 请求 |
| 逐进程控制 | Shell 内的 `start`/`stop`/`restart <name>` | 另开终端执行 `procctl ctl ...` |
| 配置重载 | Shell 内的 `reload` | 另开终端执行 `procctl reload` |
| 典型用途 | 手动观察与逐进程控制 | 前台观察输出、调试 |

两种前台模式收到首个 `SIGINT`/`SIGTERM` 都会优雅关闭，再次收到信号则强制退出。Windows 上 Ctrl+C、Ctrl+Break 和关闭控制台窗口的作用相同，但关闭窗口时系统只留约 5 秒，到时直接结束控制器，来不及停止的进程由下次 `start` 或 `stop` 清理；受管进程需要更长的停止时间时，应先用 `exit` 或 `procctl stop` 停止再关窗口。Unix 上关闭终端或 SSH 断开时收到的 `SIGHUP` 同样触发优雅关闭（但不作为强制退出的第二个信号）；用 `nohup` 启动时忽略它。

控制器主流程发生未预期的 panic 时，会记录堆栈、按正常关闭流程停止受管进程，并以退出码 `2` 结束，systemd 的 `Restart=on-failure` 会据此重新拉起。

```text
procctl start [config.yml]
procctl stop [config.yml] [--force]
procctl status
procctl restart [config.yml] [--force]
procctl reload                    # 重新读取配置，只处理新增、删除或有变化的进程
procctl ctl status [name]         # 以下 ctl 命令作用于运行中控制器的受管进程
procctl ctl start <name>
procctl ctl stop <name>
procctl ctl restart <name>
procctl ctl stop-all
procctl [config.yml]              # 前台交互模式
procctl [config.yml] --daemon     # 前台守护模式
procctl install [config.yml] [--workdir <目录>]
procctl uninstall [--workdir <目录>]
```

`[config.yml]` 是配置文件路径的占位符，可省略：省略时默认加载当前目录下的 `processes.yml`，不存在则回退到 `config.yml`。仓库根目录自带 `processes.yml`，因此快速开始中 `./procctl processes.yml` 与省略参数等价。配置文件恰好与某个操作同名（如 `start`）时，用 `--config <文件>` 指定。

`--workdir` 只能与 `install`、`uninstall` 一起使用，此时省略配置文件的默认值也取自该目录。其他操作始终作用于当前目录，带上 `--workdir` 会按用法错误处理，而不是忽略它去操作当前目录的产品。

不起作用的参数组合一律按用法错误处理（退出码 `2`），不会被忽略：`status`、`ctl`、`uninstall` 不接受配置文件参数，`--force` 只能与 `stop`、`restart` 一起使用，`--daemon` 不能与其他操作一起使用。

`stop <配置文件>` 会先校验这份配置，无效时不停止任何进程。因此把进程名误当成参数（`procctl stop web`）只会报错，不会停掉整个产品；停止单个进程用 `procctl ctl stop web`。

`stop` 和 `restart` 省略配置文件、且控制器正在运行时，沿用控制器实际加载的那一份配置（`procctl status` 会显示其路径），而不是当前目录下的默认配置：用 `procctl start custom.yml` 启动的产品，之后直接 `procctl restart` 仍以 `custom.yml` 重启，`stop --force` 也按它清理受管进程。命令行显式指定的配置文件始终优先。

控制器没有正常停止（崩溃、被强制结束、断电）时，省略配置文件的 `stop` 同样按 `status.json` 中记录的那份配置清理遗留进程；该文件已不存在时才使用默认配置。此时的 `restart` 与 `start` 相同，使用默认配置，需要另一份时应显式指定。

`start` 和 `restart` 会先在本地校验配置，有误时直接报出原因并以退出码 `1` 结束，不会拉起后台控制器；`restart` 的校验发生在停止之前，配置有误时当前运行状态保持不变。

`start`、`restart` 的退出码反映进程的实际结果，脚本和部署工具可以据此判断：

| 退出码 | 含义 |
| --- | --- |
| `0` | 控制器已运行，所有应运行的进程均已就绪 |
| `1` | 控制器未能启动（配置无效、控制器进程启动后随即退出、RPC 不可用等），或产品已登记为系统服务 |
| `2` | 命令行用法错误 |
| `3` | 控制器已运行、启动编排已结束，但有进程未就绪（启动失败、等待重试或健康检查未通过）；控制器会继续按重启策略处理它们 |
| `4` | 控制器已运行，但等待 60 秒后启动编排仍未结束（进程还在等待依赖或健康检查）；控制器继续在后台启动，可用 `procctl status` 查看 |

未就绪的进程名会列在输出中。“应运行的进程”指已启用且期望状态为 `UP` 的进程；`autoStart: false` 的进程和正常结束的一次性任务不计入。控制器已在运行时执行 `start` 不会重复拉起，退出码同样按当前进程状态给出。

交互模式在 Shell 内支持 `status [name]`、`list`、`start <name>`、`stop <name>`、`restart <name>`、`stop-all`、`reload`、`exit`/`quit`。

后台运行（`procctl start`、`--daemon`、系统服务）时没有交互 Shell，用 `procctl ctl` 对单个受管进程执行同样的操作，控制器本身保持运行：`ctl start|stop|restart <name>`、`ctl stop-all`、`ctl status [name]`。命令会等待操作完成（单个进程最长约 2 分钟，`stop-all` 最长约 5 分钟），成功返回 `0`，失败返回 `1` 并输出原因，用法错误返回 `2`。要启动的进程命令无法执行时同样返回 `1`，即使重启策略已安排稍后自动重试（此时错误信息会注明）。`ctl stop` 停止的进程期望状态变为 `DOWN`，不会被自动重启，直到再次 `ctl start`。注意 `procctl stop` 与 `procctl ctl stop <name>` 的区别：前者停止控制器和全部受管进程，后者只停止一个进程。

### 配置重载

`procctl reload` 让运行中的控制器重新读取配置文件并应用变化，控制器和没有变化的进程都保持运行。交互模式下对应 Shell 的 `reload` 命令。

重新读取的是控制器启动时使用的那个配置文件（`procctl status` 会显示其路径）。要换成另一个文件应使用 `procctl restart <新配置>`；`reload` 后面跟了另一个配置文件会直接报错。占位符在重载时重新解析，`${LATEST_SEMANTIC_VERSION}` 会取到新放进去的版本；环境变量占位符和 `<NAME>_ENABLED` 取自控制器进程自身的环境，重载不会改变它们。

控制器按解析后的结果逐个进程比较新旧配置，任何一个字段不同都算有变化：

| 进程 | 处理 |
| --- | --- |
| 配置未变 | 不受影响，实例保持运行 |
| 新增 | 加入管理；`enabled` 且 `autoStart` 的立即启动 |
| 配置有变化 | 停止旧实例。重载前处于应运行状态（`desired=UP`）的按新配置重新启动；原本停着的保持停止，除非这次把它从禁用改为启用，或把 `autoStart` 从 `false` 改为 `true`。新配置中 `enabled: false` 的不会启动 |
| 已删除 | 停止实例并移出管理，它的上一实例留下的子进程也一并终止 |

- 停止按旧依赖关系的逆序进行，启动按新依赖关系的顺序进行并等待就绪。要启动的进程所依赖的进程如果没有在运行，会被一并拉起（与 `ctl start` 相同）。
- 依赖某个变更进程的其他进程**不会**被连带重启，与 `ctl restart` 一致；需要时手动重启它们。
- 没有变化的进程即使当前是停止或失败状态，重载也不会去启动它。
- 配置有变化但保持停止的进程，如果上一实例还留有子进程在运行（见「主进程自行退出后留下的子进程」），重载不会动它们；之后启动或停止该进程时再按常规处理。
- 重载不做控制器启动时那样的遗留进程清理（按关键字、端口查找）；新增的进程如果已有一个不受管的实例在运行，新实例可能因端口冲突而启动失败。

新配置先整体校验（语法、未知字段、依赖是否存在、循环依赖等）。**校验不通过时不做任何变更**，命令以退出码 `1` 结束并给出原因。正在运行的进程的新配置中，`${LATEST_SEMANTIC_VERSION}` 没有找到匹配的文件（例如旧版本已删除、新版本还没有放好）时同样整体拒绝，不会为一份多半起不来的配置停掉它。除此之外新配置一定生效，逐个进程的处理结果会列出来；有进程处理失败（例如新实例未就绪）时退出码同样为 `1`，控制器继续按重启策略处理它们。旧实例无法确认已退出的进程不会启动新实例，以免两个实例同时运行，需要人工处理后再 `ctl start`。

`reload` 最长等待约 5 分钟。产品登记为系统服务时同样可用：它只通过本机 RPC 通知运行中的控制器，不经过服务管理器。

在管理员/root 权限下运行 `install`：Windows 注册 Automatic Windows Service，Linux 安装并 enable `procctl-<目录名>.service`。一台机器部署多个产品时，每个产品应使用独立目录、配置、数据目录和服务名（注意服务名由根目录最后一级目录名生成，安装前会检查重名冲突，不同父路径下的同名目录也会映射为同一服务名）。目录名含中文等非 ASCII 字符时，服务名末尾会追加由目录名计算的 8 位摘要，例如 `procctl-product-xxxxxxxx`，以 `install` 输出的名字为准；早期版本为这类目录安装的服务不带摘要，仍可正常识别和卸载。

`uninstall` 先停止服务，确认它已停止后才删除登记；服务停不下来（最长等待约 3 分钟）时报错并以退出码 `1` 结束，不做删除。

`uninstall` 只卸载登记给当前产品目录的服务，没有登记过的目录以退出码 `1` 结束。同名服务登记的是另一个目录时会报错并给出那个目录，不做任何改动；确实要卸载它时用 `--workdir <目录>` 指定。

产品目录登记为服务后，后台控制器应由服务管理器启动。`procctl start`、`procctl restart`（以及 `scripts/` 下的 start、restart 脚本）不会再自行拉起独立的守护进程，而是报错并提示改用 `net start`/`net stop`（Windows）或 `systemctl start`/`systemctl restart`（Linux）。否则服务会显示已停止，实际却有一个不受服务管理器管理、以当前用户身份运行的控制器占着实例锁，开机自启和服务启停都会失效。`restart` 的判断发生在停止之前，不会把产品留在停止状态；`procctl stop` 和 `procctl status` 不受影响。需要恢复手动管理时先执行 `procctl uninstall`。

是否已登记按“当前目录对应的服务名存在，且该服务登记的产品目录就是当前目录”判断（Windows 读取服务命令行中的 `--workdir`，Linux 读取 unit 的 `WorkingDirectory`），只需查询权限，不要求管理员/root。

Windows 服务安装时会配置故障恢复策略：控制器进程异常退出（崩溃、被强制结束）后，服务管理器依次在 5 秒、30 秒后重启服务，此后每分钟重试一次；服务连续正常运行 1 小时后失败计数清零。重新拉起的控制器会先清理上次留下的受管进程再重新启动它们。通过 `net stop` 或 `procctl stop` 正常停止的服务不会被重新拉起。作用与 Linux unit 中的 `Restart=on-failure` 相同，也包括服务启动时初始化失败（如配置无效）的情况。早期版本安装的服务没有恢复策略，或恢复策略不包括初始化失败，升级后需执行 `uninstall` 再 `install`。

Windows 关机或重启时，服务在预关机阶段收到通知并优雅停止受管进程，安装时登记的等待时间为 150 秒，大于控制器自身 2 分钟的关闭预算。早期版本安装的服务没有登记这个时间，系统通常只等 10 秒，升级后同样需执行 `uninstall` 再 `install`。

Linux 的 unit 使用 `KillMode=mixed`：`systemctl stop` 只向 procctl 发送 `SIGTERM`，由它按依赖逆序关闭受管进程并执行 `shutdown.command`；`TimeoutStopSec` 为 180 秒，大于控制器自身 2 分钟的关闭预算。早期版本安装的 unit 不含这两项，升级后需执行 `uninstall` 再 `install` 重新生成。

`stop --force` 只会在确认目标 PID 的可执行文件与当前 `procctl` 相同后强制终止 Controller，随后持有实例锁执行遗留进程清理。清理要用的配置无效时不会强制终止，以免留下一批无人看管的进程。控制器正在关闭时也会立即终止它，不再等待优雅关闭。产品登记为系统服务时，服务管理器会把被强制终止的控制器重新拉起，要让它保持停止应使用 `net stop` 或 `systemctl stop`。

`stop` 等控制器退出后会核对 `pids.json`：仍有登记的受管进程在运行的（例如控制器在关闭途中被强制结束）继续清理，清理后仍无法终止的列出进程名和 PID，并以退出码 `1` 结束。

控制器开始关闭后就不再应答 RPC，停完受管进程可能还需要一段时间。此时执行 `stop` 会等它退出，`restart` 等它退出后再启动，`start` 则提示它正在关闭并以退出码 `1` 结束。

控制器占着实例锁却不应答 RPC、又不是正在关闭（失去响应，或是不提供 RPC 的前台交互模式）时，各命令都不会把它当作未运行，而是在几秒内说明是哪一种情形并以退出码 `1` 结束，`start` 也不会在旁边再拉起一个；`stop`、`restart` 加上 `--force` 时从 `status.json` 取得它的 PID，除可执行文件外还要求它的创建时间早于该文件的写入时间，都符合才强制终止，否则拒绝操作。

## 日志与环境变量

控制器自身的日志同时写入 stderr 和 `logs/procctl.log`（目录由 `LOGGING_DIR` 指定），单文件 32 MiB，最多保留 20 个归档（受管进程的输出文件见「配置」一节的 `output`）。日志文件的滚动只由持有实例锁的控制器进程负责；`start`、`stop`、`status`、`reload`、`ctl` 等命令行操作往同一个文件里追加自己的几行日志，但既不滚动也不长期占用文件。后台守护（`start` 拉起）分离会话并丢弃 stdout/stderr，应通过日志文件或 systemd journal 排查；手动前台运行 `--daemon` 时 stderr 仍输出到终端，便于调试。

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

[验证矩阵](./docs/verification-matrix.md) 按 功能 × 平台 × 运行模式 × 权限 逐格列出预期结果、依据的测试，以及尚未验证的组合。其中命令与控制器状态、启动方式与结束方式的表格直接用作测试的期望值，改变行为时应先改表格。

可见控制台的用例会在桌面上打开窗口，默认跳过，需要时单独执行：

```powershell
$env:PROCCTL_VISIBLE_TESTS = '1'; go test . -run TestE2ELaunchMatrix -count=1
```

主要目录：

```text
config/             YAML DTO、严格解析与运行时 ProcessSpec
process/            Controller、ProcessSupervisor、Runner、Prober、清理和 PID 注册表
internal/localrpc/  Unix socket / Windows named pipe RPC
internal/app/       运行期、状态快照、RPC handler 和日志
internal/rollfile/  日志与输出文件的归档
internal/control/   start/stop/status/restart/reload/ctl 外部命令
internal/service/   Windows 服务与 systemd 的安装、卸载和运行
internal/platform/  后台进程启动等平台差异
internal/atomicfile/ 状态文件与 PID 注册表的原子替换
cli/                前台交互 Shell
docs/               验证矩阵
```
