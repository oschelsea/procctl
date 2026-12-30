# 验证矩阵

procctl 的行为取决于四件事的组合：**功能 × 平台 × 运行模式 × 权限**。单看某一项都有测试，缺陷往往藏在没人试过的组合里。本文把组合逐格列出，写明每一格的结果和依据，没有验证过的如实标出。

最近一次逐格核对：2026-12-29，Windows 11 Pro（未提升权限的普通终端），Go 1.27。Linux 与 macOS 只做了交叉编译和 `go vet`，没有执行。

## 怎样读、怎样维护

| 标记 | 含义 |
| --- | --- |
| 实测 | 核对时真的执行过：真实的 procctl，或控制器代码加真实的子进程、管道、窗口与文件 |
| 模拟 | 核对时执行过，但有一侧是替身：服务管理器、另一个用户，或内存中的假进程 |
| 仅编译 | 有能在该平台执行的测试，核对时只通过了编译和 `go vet` |
| 未验证 | 没有执行过，也没有测试能代表它 |
| 不适用 | 这种组合不存在 |

- 第 2、3、5 节的表格同时是测试的输入：测试读取本文件，逐格执行真实的 procctl，与单元格比对。改变行为时先改表格。
- 本文引用的测试名由 `TestMatrixDocumentCitesExistingTests` 检查，改名或删除测试后必须同步。
- 新增命令、运行模式或状态时，先在表中加上行或列，再逐格填写；填不出依据的写“未验证”。

## 1. 总览：功能 × 平台与运行模式

| 功能 | Windows 交互 | Windows 前台守护 | Windows 后台 | Windows 服务 | Linux 交互、前台、后台 | Linux systemd | macOS |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 启动、依赖编排 | 实测 | 实测 | 实测 | 模拟 | 仅编译 | 未验证 | 仅编译 |
| 外部命令（第 2 节） | 实测 | 实测 | 实测 | 模拟 | 仅编译 | 未验证 | 仅编译 |
| 其他用户执行命令（第 3 节） | 模拟 | 模拟 | 模拟 | 模拟 | 未验证 | 未验证 | 未验证 |
| 单进程启停、重载 | 实测 | 实测 | 实测 | 模拟 | 仅编译 | 未验证 | 仅编译 |
| 优雅关闭（第 6 节） | 实测 | 实测 | 实测 | 模拟 | 仅编译 | 未验证 | 仅编译 |
| 控制器崩溃后恢复 | 实测 | 实测 | 实测 | 未验证 | 仅编译 | 未验证 | 仅编译 |
| 安装、卸载（第 9 节） | 不适用 | 不适用 | 不适用 | 见第 9 节 | 不适用 | 模拟 | 不适用 |

“前台守护”与“后台”是同一段代码（后者由 `start` 以 `--daemon` 拉起），差别只在有没有控制台。

## 2. 外部命令 × 控制器状态（同一用户）

单元格是 `退出码 控制器 受管进程`，后两项比较执行命令前后的 PID：`-` 前后都没有，`+` 新启动，`=` 仍是原来那个，`×` 已结束，`↻` 换成了新的，`!` 旧的还在又多出一个（任何一格都不允许出现）。单个进程的 `ctl` 命令作用于 `web`。

<!-- matrix:commands -->

| 控制器状态 | `start` | `stop` | `stop --force` | `restart` | `restart --force` | `reload` | `status` | `ctl status` | `ctl start` | `ctl stop` | `ctl restart` | `ctl stop-all` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 从未运行 | 0 + + | 0 - - | 0 - - | 0 + + | 0 + + | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - |
| 已停止 | 0 + + | 0 - - | 0 - - | 0 + + | 0 + + | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - |
| 崩溃后 | 0 + ↻ | 0 - × | 0 - × | 0 + ↻ | 0 + ↻ | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = |
| 交互 | 1 = = | 1 = = | 0 × × | 1 = = | 0 ↻ ↻ | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 前台守护 | 0 = = | 0 × × | 0 × × | 0 ↻ ↻ | 0 ↻ ↻ | 0 = = | 0 = = | 0 = = | 0 = = | 0 = × | 0 = ↻ | 0 = × |
| 后台 | 0 = = | 0 × × | 0 × × | 0 ↻ ↻ | 0 ↻ ↻ | 0 = = | 0 = = | 0 = = | 0 = = | 0 = × | 0 = ↻ | 0 = × |
| 启动中 | 4 = = | 0 × × | 0 × × | 0 ↻ ↻ | 0 ↻ ↻ | 0 = = | 0 = = | 0 = = | 0 = = | 0 = × | 0 = ↻ | 0 = × |
| 关闭中 | 1 = = | 0 × × | 0 × × | 0 ↻ ↻ | 0 ↻ ↻ | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 失去响应 | 1 = = | 1 = = | 0 × × | 1 = = | 0 ↻ ↻ | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |

- “崩溃后”指控制器被强行结束、受管进程还在；“启动中”指进程还没通过健康检查；“关闭中”指正在执行 `shutdown.command`；“失去响应”指控制器进程被挂起。
- 每一格另外要求：控制器还在运行时输出里不能说“未运行”；控制器退出后它的 `shutdown.command` 不能还在运行；没有一格会等到几分钟的操作时限。
- 依据：`TestE2ECommandMatrix`。期望值在 Windows 上得到；该测试在 Linux、macOS 上同样可以执行，首次执行若有出入，要先分清是缺陷还是平台差异。

## 3. 外部命令 × 控制器状态（另一个普通用户）

控制器由当前用户运行，命令以无法访问其进程、管道的身份执行。“目录可写 / 只读”是执行命令的用户对产品目录的权限。

<!-- matrix:other-user -->

| 控制器状态 | `start` | `stop` | `stop --force` | `restart` | `restart --force` | `reload` | `status` | `ctl status` | `ctl start` | `ctl stop` | `ctl restart` | `ctl stop-all` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 从未运行，目录可写 | 未验证 | 0 - - | 0 - - | 未验证 | 未验证 | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - |
| 从未运行，目录只读 | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - |
| 已停止，目录可写 | 未验证 | 0 - - | 0 - - | 未验证 | 未验证 | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - |
| 已停止，目录只读 | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - | 1 - - |
| 崩溃后，目录可写 | 未验证 | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = |
| 崩溃后，目录只读 | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = | 1 - = |
| 交互，目录可写 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 交互，目录只读 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 后台，目录可写 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 后台，目录只读 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 失去响应，目录可写 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 失去响应，目录只读 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 关闭中，目录可写 | 1 = = | 0 × × | 1 = = | 未验证 | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |
| 关闭中，目录只读 | 1 = = | 0 × × | 1 = = | 1 × × | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = | 1 = = |

- 依据：`TestE2ECommandMatrixAsAnotherUser`，用受限令牌**模拟**另一个用户（仅 Windows）。它不能代表“另一个用户自己启动控制器”，这些格子是“未验证”。
- “崩溃后”两行还要求：对方清理不了的遗留进程仍有登记，控制器原来的用户随后执行 `stop` 能清理它。
- “关闭中”的 `stop` 只是等控制器退出，不需要连接它，因此返回 0。

## 4. 命令 × 命令（同时执行）

`start`、`stop`、`stop --force`、`restart`、`restart --force`、`reload`、`ctl restart` 两两组合（含自身）共 28 对，对着运行中的后台控制器同时执行。先后不定，因此不规定退出码，只要求：至多一个控制器在运行；没有无人看管的受管进程；之后执行 `stop` 全部停下。

- Windows 实测，Linux、macOS 仅编译：`TestE2EConcurrentCommands`。
- 两条命令同时从停止状态启动、同时停止：`TestConcurrentStartAndStop`、`TestStopWaitsForOfflineCleanup`、`TestKillControllerThatIsAlreadyGone`。
- 交互 Shell 与 RPC 各自并发：`TestControllerRuntimeRPCConcurrentLifecycle`、`TestControllerUnderRandomOperations`、`TestSupervisorUnderRandomOperations`。

## 5. 受管进程的启动方式 × 结束方式（Windows）

重启策略是默认的 `on-failure`。“停止”表示之后不再启动，“重启”表示出现新实例；两种结果都要求旧实例（包括批处理调用的真实程序）已经退出，可见窗口已经消失。

<!-- matrix:launch -->

| 启动方式 | `ctl stop` | `stop` | 控制器崩溃后 `stop` | 程序返回 0 | 程序返回 3 | 真实进程被结束 | 外层 cmd 被结束 | 关闭窗口 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 隐藏，程序 | 停止 | 停止 | 停止 | 停止 | 重启 | 重启 | 不适用 | 不适用 |
| 隐藏，批处理 | 停止 | 停止 | 停止 | 停止 | 重启 | 重启 | 重启 | 不适用 |
| 可见，程序 | 停止 | 停止 | 停止 | 停止 | 重启 | 重启 | 重启 | 重启 |
| 可见，批处理 | 停止 | 停止 | 停止 | 重启 | 重启 | 重启 | 重启 | 重启 |

- 依据：`TestE2ELaunchMatrix`。可见窗口的两行会在桌面上真的打开控制台，默认跳过，设置 `PROCCTL_VISIBLE_TESTS=1` 后执行。
- 可见批处理“程序返回 0”仍会重启，是有意为之：批处理被外部关闭时会错误地返回 0，因此一律按失败处理（见 README「强制终止、cmd 包装与操作系统差异」）。

启动方式的其他维度：

| 维度 | 隐藏，程序 | 隐藏，批处理 | 可见，程序 | 可见，批处理 | Linux、macOS |
| --- | --- | --- | --- | --- | --- |
| 参数原样到达 | 实测 `TestRunnerPassesLaunchContext` | 实测 `TestBatchArgumentsAreNotInterpretedByCmd` | 实测 `TestVisibleConsoleArgumentsSurviveCmd` | 实测 `TestBatchArgumentsAreNotInterpretedByCmd` | 仅编译 `TestRunnerPassesLaunchContext` |
| 省略扩展名、只在工作目录中 | 实测 `TestBareCommandInWorkingDirectoryStartsThroughConfig` | 实测，同左 | 实测，同左 | 实测，同左 | 不适用 |
| 命令不存在时立即报错 | 实测 `TestRunnerRejectsUnstartableCommands` | 实测，同左 | 实测 `TestVisibleConsoleRejectsMissingCommand` | 实测，同左 | 仅编译 `TestRunnerRejectsUnstartableCommands` |
| 退出码如实返回 | 实测 `TestRunnerPassesLaunchContext` | 实测 `TestE2ELaunchMatrix` | 实测 `TestVisibleConsoleReportsExitCodeOfProgram` | 不适用（一律按失败处理） | 仅编译 `TestRunnerPassesLaunchContext` |
| 输出重定向 | 实测 `TestRunnerOutputRedirection` | 实测 `TestBatchOutputRedirection` | 不适用 `TestVisibleConsoleLeavesOutputFilesAlone` | 不适用，同左 | 仅编译 `TestRunnerOutputRedirection` |

## 6. 关闭的触发方式 × 运行模式

Windows：

| 触发方式 | 交互 | 前台守护 | 后台 | 服务 |
| --- | --- | --- | --- | --- |
| Ctrl+C、Ctrl+Break | 实测 `TestE2EConsoleEvents` | 实测，同左 | 不适用（没有控制台） | 不适用 |
| 优雅关闭途中再按 Ctrl+C | 实测，同上：立即以 1 退出，遗留由下一条命令清理 | 实测，同左 | 不适用 | 不适用 |
| 关闭控制台窗口 | 实测，同上：系统只给约 5 秒 | 实测，同左 | 不适用 | 不适用 |
| `exit`、标准输入关闭 | 实测 `TestInteractiveLifecycle`、`TestShellExitCommands` | 不适用 | 不适用 | 不适用 |
| `procctl stop` | 不提供 RPC，见第 2 节 | 实测 `TestE2ECommandMatrix` | 实测，同左 | 模拟 `TestServiceHandlerLifecycle` |
| `net stop`、预关机、关机通知 | 不适用 | 不适用 | 不适用 | 模拟 `TestServiceHandlerLifecycle` |
| 用户注销、系统关机 | 未验证 | 未验证 | 未验证 | 模拟，同上 |
| 控制器主流程 panic | 实测 `TestAbortOnPanicStopsManagedProcessesAndFailsExitCode` | 实测，同左 | 实测，同左 | 未验证 |

后台控制器没有控制台，注销和关机时收不到通知，预计会被系统直接结束，由下次启动时的遗留清理收拾；需要随系统有序关闭时应登记为服务。

Linux、macOS：

| 触发方式 | 交互、前台守护 | 后台 | systemd（仅 Linux） |
| --- | --- | --- | --- |
| `SIGINT`、`SIGTERM`、第二个信号强制退出 | 仅编译 `TestE2ESignals` | 仅编译，同左 | 未验证 |
| `SIGHUP`、`nohup` | 仅编译，同上；信号选择的逻辑 `TestShutdownSignals`、`TestWaitForceSignalIgnoresHangup` 在 Windows 上实测 | 不适用（已脱离终端） | 不适用 |
| 输出管道的读端先退出 | 仅编译 `TestE2ESurvivesBrokenPipe` | 不适用 | 不适用 |
| `exit`、标准输入关闭 | 仅编译 `TestInteractiveLifecycle` | 不适用 | 不适用 |
| `procctl stop` | 仅编译 `TestE2ECommandMatrix` | 仅编译，同左 | 未验证 |
| `systemctl stop` | 不适用 | 不适用 | 未验证；unit 内容 `TestSystemdUnitLeavesOrderedShutdownToController` 实测 |

## 7. 受管进程生命周期 × 平台

状态机（何时启动、何时重启）用内存中的假进程验证，与平台无关；真正创建、终止进程的部分用真实进程验证。

| 行为 | Windows | Linux、macOS | 依据 |
| --- | --- | --- | --- |
| 重启策略 × 退出码 | 模拟；`on-failure` 见第 5 节实测 | 仅编译 | `TestRestartPolicyMatrix`、`TestRestartBudget`、`TestStartFailureFollowsRestartPolicy` |
| 退避、抖动、计数清零 | 模拟 | 仅编译 | `TestBackoffGrowsExponentiallyUpToMaxDelay`、`TestBackoffJitterStaysInRange`、`TestStableRunResetsRestartCount` |
| 依赖顺序、并行启动、下游阻塞 | 模拟与实测 | 仅编译 | `TestSameLevelStartsInParallel`、`TestDependentWaitsForHealthyDependency`、`TestControllerStartsDependencyDAGAndShutsDown` |
| 优雅停止：`shutdown.command` | 实测 | 仅编译 | `TestTerminateEscalatesWhenInstanceIgnoresShutdownCommand`、`TestTerminateStillWaitsWhenShutdownCommandExitsNonZero`、`TestTerminateDoesNotWaitWhenShutdownCommandCannotRun` |
| 优雅停止：窗口关闭请求 | 实测 | 不适用 | `TestStopAsksWindowToClose`、`TestStopForcesWindowThatRefusesToClose` |
| 优雅停止：控制台程序收不到请求 | 实测 | 不适用 | `TestTerminateSkipsGracefulWaitWhenTreeCannotBeSignaled` |
| 优雅停止：`SIGTERM` 后等待、到期 `SIGKILL` | 不适用 | 仅编译 | `TestTerminateWaitsShutdownTimeoutAfterSIGTERM`、`TestTerminateForceKillsAfterShutdownTimeout` |
| 停止整棵进程树、收尾窗口 | 实测 | 仅编译 | `TestSupervisorStopsEntireProcessTree`、`TestStopLetsChildrenFinishWithinGrace`、`TestStopTerminatesChildrenAfterShutdownCommand` |
| 主进程退出后留下的子进程 | 实测 | 仅编译 | `TestSupervisorTerminatesLeftoverChildrenBeforeRestart`、`TestSupervisorStopTerminatesLeftoversOfExitedLeader`、`TestControllerShutdownTerminatesLeftovers` |
| 僵尸进程不算仍在运行 | 不适用 | 仅编译（Linux） | `TestZombiesDoNotKeepProcessGroupAlive`、`TestZombieIsNotAlive` |
| 停止失败后保留实例、重试 | 模拟 | 仅编译 | `TestStopFailureKeepsInstanceUntilRetrySucceeds`、`TestRestartResumesWhenInstanceExitsAfterFailedStop` |
| 健康检查：TCP、HTTP | 实测 | 仅编译 | `TestNetworkHealthProberTCPAndHTTP`、`TestHTTPProbeStatusCodes`、`TestHTTPProbeRequiresHTTPStatusLine` |
| 健康检查 × 策略（`never` 不重启，其余重启） | 模拟 | 仅编译 | `TestUnhealthyProcessIsRestarted`、`TestNeverPolicyRecoversFromUnhealthy`、`TestSupervisorStartPeriodIgnoresFailuresBeforeFirstSuccess` |
| 重载：新增、删除、修改、禁用、无变化 | 实测 | 仅编译 | `TestReloadOnlyTouchesProcessesThatChanged`、`TestReloadStopsProcessThatBecameDisabled`、`TestReloadWithIdenticalConfigIsANoOp` |
| 重载：配置无效、预算用完、旧实例停不掉 | 实测与模拟 | 仅编译 | `TestReloadRejectsInvalidConfigAndChangesNothing`、`TestReloadThatRunsOutOfBudgetAfterStopping`、`TestReloadDoesNotStartReplacementWhileOldInstanceMayStillRun` |

## 8. 遗留清理：来源 × 能否确认身份

| 来源 | 身份一致 | PID 已被复用 | 当前用户无权访问 | Linux、macOS |
| --- | --- | --- | --- | --- |
| 登记的主进程 | 实测 `TestCleanupKillsRegisteredInstanceWhenCommandNoLongerMatches` | 实测 `TestCleanupSparesProcessWhenCreateTimeDiffers` | 实测 `TestCleanupKeepsRecordOfInaccessibleInstance` | 仅编译；无权访问的情形未验证 |
| 登记的残留子进程 | 实测 `TestCleanupTerminatesEveryRecordedLeftover` | 实测 `TestCleanupSparesRecordedLeftoverWhenCreateTimeDiffers` | 未验证 | 仅编译 |
| 未执行完的 `shutdown.command` | 实测 `TestCleanupTerminatesUnfinishedShutdownCommand` | 实测，同左 | 未验证 | 仅编译 |
| 已禁用或已删除的进程 | 实测 `TestCleanupTerminatesInstancesOfDisabledAndRemovedProcesses` | 同第一行 | 同第一行 | 仅编译 |
| 旧版本写入、没有创建时间 | 实测 `TestCleanupLegacyRecordRequiresMatchingCommand` | 实测 `TestCleanupSparesUnverifiableLegacyRecords` | 未验证 | 仅编译 |
| 命令行关键字 | 实测 `TestCleanupByKeywords` | 不适用 | 未验证 | 仅编译 |
| 端口 | 实测 `TestCleanupByPort`、`TestCleanupSkipsUnknownPortProcessByDefault` | 不适用 | 未验证 | 仅编译 |

## 9. 系统服务 × 权限

| 操作 | Windows 普通权限 | Windows 管理员 | Linux | macOS |
| --- | --- | --- | --- | --- |
| `install` | 实测 `TestE2EServiceCommandsWithoutElevation`：说明需要管理员 | 未验证 | 未验证；unit 内容 `TestSystemdUnitWithAwkwardPaths` 实测 | 未验证（应拒绝） |
| `install`，路径无效 | 实测 `TestInstallRejectsInvalidPaths` | 实测，同左（检查先于权限） | 未验证 | 不适用 |
| `uninstall`，本目录登记过 | 实测，同第一行 | 未验证；先停后删 `TestStopServiceBeforeUninstall` 模拟 | 模拟 `TestRemoveSystemdUnit`、`TestRemoveSystemdUnitReportsFailure` | 未验证（应拒绝） |
| `uninstall`，未登记或属于别的目录 | 实测 `TestUninstallOfUnregisteredProduct` | 未验证；归属判断 `TestFindOwnService` 模拟 | 仅编译 `TestSystemdOwnerReadsUnit`、`TestEnabledInSystemd` | 不适用 |
| 直接运行 `--service` | 实测 `TestRunServiceFailures`：以 1 退出，不留下进程 | 未验证 | 未验证（应拒绝） | 未验证（应拒绝） |
| 服务初始化、停止、预关机 | 不适用 | 模拟 `TestServiceHandlerLifecycle`、`TestServiceReportsProgressWhileInitializing` | 未验证 | 不适用 |
| 服务崩溃后自动恢复 | 不适用 | 未验证；恢复动作 `TestServiceRecoveryActionsAlwaysRestart` 实测 | 未验证 | 不适用 |

产品已登记为服务时，外部命令的行为：

| 命令 | 结果 | Windows | Linux |
| --- | --- | --- | --- |
| `start`、`restart` | 拒绝并提示改用服务管理器，停止之前就拒绝 | 模拟 `TestStartRefusals`、`TestRestartRefusesBeforeStoppingWhenProductIsServiceManaged` | 仅编译 |
| `stop --force` | 提示服务会被重新拉起 | 模拟 `TestForcedStopOfServiceManagedController` | 仅编译 |
| `status`、`stop`、`reload`、`ctl`，普通用户 | 说明没有权限，不当作未运行 | 模拟 `TestCommandsReportPermissionDenied`、`TestStopReportsPermissionDeniedInsteadOfUnresponsive`、`TestDialReportsPermissionDeniedForInaccessiblePipe` | 仅编译 |
| `status`、`stop`、`reload`、`ctl`，管理员 | 与后台模式相同 | 未验证 | 未验证 |

`scripts/verify-windows-service.ps1` 在管理员终端中登记一个临时服务，真实地检查安装、崩溃恢复、拒绝误卸载、停止与卸载。本轮**没有执行**它。它也不覆盖：服务运行时的 `start`/`restart` 拒绝、`reload`、`ctl`、`procctl stop`、`stop --force`，以及普通用户被拒绝。

## 10. 环境变量 × 运行模式

| 变量 | Windows 交互、前台守护、后台 | Windows 服务 | Linux、macOS | systemd |
| --- | --- | --- | --- | --- |
| `DATA_DIR` | 实测 `TestE2EEnvironmentVariables` | 模拟 `TestRunServiceFailures`：不读取 | 仅编译 | 未验证 |
| `LOGGING_DIR`、`LOG_LEVEL` | 实测，同上 | 未验证 | 仅编译 | 未验证 |
| `<NAME>_ENABLED` | 实测，同上；取值 `TestEnabledEnvironmentOverride` | 未验证 | 仅编译 | 未验证 |
| `NO_COLOR` | 实测 `TestNoColorInRealConsole`、`TestConsoleColorOnlyForTerminals` | 不适用 | 不适用（日志从不带颜色） | 不适用 |

## 11. 与平台、模式、权限无关或关系不大的部分

这些测试在各平台都能执行；Windows 实测，Linux、macOS 仅编译。

| 功能 | 依据 |
| --- | --- |
| 配置：默认值、每条校验规则、边界值 | `TestLoaderAppliesDocumentedDefaults`、`TestValidateSpecsRejectsEachInvalidField`、`TestValidateSpecsAcceptsBoundaryValues` |
| 配置：未知字段、多文档、任意内容不崩溃 | `TestStrictDecodingReportsEveryProblem`、`TestLoadAcceptsSingleDocumentOnly`、`FuzzLoad` |
| 占位符与版本号 | `TestPlaceholderPrecedence`、`TestLatestVersionInEveryDocumentedField`、`TestLatestVersionFollowsLinks` |
| 命令行用法与退出码 | `TestE2EExitCodes`、`TestParseArgsOperations`、`TestParseArgsFlags`、`TestParseArgsCtl` |
| 交互 Shell 的命令 | `TestShellControlsProcesses`、`TestShellReload`、`TestShellReportsUsageProblems` |
| `scripts/` 下的启停脚本（`.bat` 实测，`.sh` 未执行） | `TestProductScripts` |
| 日志滚动、输出归档 | `TestSizeRollingWriter`、`TestOnlyInstanceOwnerRotatesTheLog`、`TestRunnerArchivesOversizedOutputOnStart`、`TestRotate` |
| 日志、状态文件正被其他程序读取（仅 Windows 存在此问题） | `TestLogArchivesSurviveWhileLogIsBeingViewed`、`TestFinalStatusSurvivesTransientReader`、`TestRegistryPersistsDespiteTransientReader` |
| `status.json` 与 RPC 的字段契约 | `TestStatusFileContract`、`TestSnapshotJSONFieldNames`、`TestCallRoundTripsEveryField` |
| RPC：无效请求、断开、关闭、处理中崩溃 | `TestServerRejectsBadRequestsBeforeHandler`、`TestServerSurvivesClientsThatHangUp`、`TestRPCHandlerPanicDoesNotCrashController` |
| RPC 端点的访问控制 | Windows 实测 `TestDialRejectsPipeOfAnotherUser`、`TestTrustedPipeOwner`；Unix 仅编译 `TestUnixSocketPermissionsAndCleanup` |

## 12. 尚未验证的格子，以及怎样补上

| 范围 | 需要的条件 |
| --- | --- |
| Linux、macOS 的全部“仅编译” | 在对应系统上以普通用户执行 `go test ./...`；Linux 另以 root 执行一次 |
| Windows 服务的安装、恢复、停止、卸载 | 管理员终端执行 `scripts/verify-windows-service.ps1` |
| 服务运行时的外部命令（管理员与普通用户） | 在上面的脚本中增加检查，或手工执行 |
| systemd 的安装、停止、恢复 | 一台可以登记服务的 Linux，root 权限 |
| 另一个真实用户自己启动控制器、清理对方的遗留 | 第二个本地账户 |
| 注销、关机时的前台与后台控制器 | 能够注销和重启的测试机或虚拟机 |
| 并发问题的竞态检测 | 有 C 编译器的环境中执行 `go test -race ./...` |
