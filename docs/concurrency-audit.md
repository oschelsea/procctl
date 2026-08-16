# 并发与执行正确性审计

## 结论

控制器采用 Controller + 每进程 Supervisor 的分层监督模型：单进程状态只由 Supervisor 的串行事件
循环修改，后台任务只能提交事件，不能直接写状态；所有异步结果携带 generation/token，过期结果
被丢弃。本轮对 2.0 源码重新审计后，未发现新的数据竞争；事件循环外的共享状态（快照、PID 注册表、
Controller 操作闸门）均通过 `atomic.Value`、`sync.RWMutex` 或 `opMu` 串行化。以下列出审计发现的
薄弱点及本轮修复。

## 历史问题（1.x，已被 2.0 架构消除）

1. 已排队的自动重启不检查用户最新意图，可能在 `stop`/`stop-all` 后重新拉起进程。
2. 旧健康检查无法中断正在进行的网络调用，返回后会覆盖新实例健康状态。
3. 旧进程退出回调与状态没有绑定 generation，可能污染新实例。
4. 启动超过固定等待时间时，shutdown 与仍在执行的 StartAll 并发。
5. `healthCheckInterval: 0` 可通过验证并触发 `time.NewTicker(0)` panic。
6. 状态文件由多个独立 getter 组装，重启期间可能产生混合快照。

2.0 以 Controller + Supervisor actor、generation/token 事件、`Wait` 作为退出唯一确认、
Controller 独占依赖 DAG 与 shutdown 闸门等方式消除上述问题。

## 本轮审核发现的薄弱点与修复

1. **终止确认依赖 PID 存活轮询**：`runner.Terminate` 用 `IsPidAlive(pid)` 判断进程是否退出，
   进程退出后 PID 被复用时可能误判仍在运行，甚至对无关进程树执行强制终止。已改为以 `cmd.Wait`
   为唯一权威：`ProcessHandle` 新增 `Done()` 通道，`Start` 内部即启动 `Wait`，Terminate 在优雅
   关闭、强杀后均等待该通道；即使 PID 被复用也不会误杀。（`process/runner.go`）
2. **Stop 失败时 Supervisor 无法关闭**：`Close` 在 `Stop` 返回 `STOP_FAILED` 等真实错误时直接返回，
   事件循环与定时器继续运行。已改为记录警告后继续发送 closeRequest，确保循环退出、
   定时器取消、worker 等待完成。（`process/supervisor.go`）
3. **依赖启动失败后目标进程悬挂**：`StartProcess` 在 ctx 取消或启动失败时，若 `WAITING_DEPENDENCY`
   已写入却无人推进，目标进程会永远停在等待依赖。已改为所有失败路径统一调用
   `notifyDependencyFailed`，且通知使用独立超时上下文，不受调用方 ctx 取消影响；
   目标进程会从 `WAITING_DEPENDENCY` 转入 `FAILED`。（`process/controller.go`）
4. **重启已禁用进程时先启动其依赖**：`RestartProcess` 原来先拉起依赖树再在 Supervisor 层拒绝，
   产生副作用。已改为先校验目标进程存在且启用，再启动依赖。（`process/controller.go`）
5. **Windows 进程树终止固定睡眠 2 秒**：`killProcessTreeByPid` 优雅终止后无条件 `Sleep(2s)`，
   已退出的进程树也会拖慢关闭。已改为最多 2 秒的 100ms 轮询，提前退出立即返回。
   （`process/tree_windows.go`）
6. **`stop --force` 在 RPC 失败时仍空等 120 秒**：原实现无论关闭请求是否送达都会等待
   `stopWaitTimeout`。已改为仅当优雅关闭请求成功后等待；请求失败且 `--force` 时立即执行
   身份校验与强制终止。（`internal/control/ops.go`）

## 已验证的并发保证

- Supervisor 的 mailbox 为有缓冲通道，`emit` 在 loop 退出后丢弃事件；所有定时器事件、健康结果、
  终止结果和退出事件均校验 generation/token，过期事件只能清理自身资源。
- `handleExit` 是停止成功的唯一依据：Terminate 返回 nil 后仍必须等待 `Wait` 事件；
  停止确认超时进入 `STOP_FAILED` 并保留 PID 注册记录，进程实际退出后仍会正确清理。
- `Controller` 的 `opMu` 串行化 start/stop/restart/StartAll/StopAll/Shutdown；
  `BeginShutdown` 关闭启动闸门后拒绝新启动，`StartAll` 通过 ctx 取消快速退出。
- 快照经 `atomic.Value` 发布；PID 注册表使用 `sync.RWMutex` 且写盘为 tmp+rename 原子替换。
- StatusWriter 的 `WriteFinal` 先停止周期写入再写 `STOPPED`，周期快照不会覆盖最终状态。

## 已知限制（有意保留）

- 手动关闭在 Supervisor 已关闭后（如 `STOP_FAILED` 后进程长期不退出）不会等待进程消失；
  注册表记录保留到进程实际退出或下次启动清理。
- 交互模式信号处理与 Shell 均可能触发关闭，`shutdownOnce` 保证关闭逻辑只执行一次；
  收到第二个信号会直接强制退出。
- `status.json` 仅作为监控快照，控制以 RPC 为准；关闭期间 RPC 先于进程停止被关闭，
  `status` 命令此时回退显示最后快照。

## 验证要求

- 单元测试覆盖状态转换、旧事件隔离、启动中关闭、停止确认超时与进程树终止。
- 持续执行 `go test ./...`、`go vet ./...` 与 `go test -race ./...`。