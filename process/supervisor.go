package process

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"procctl/config"
)

var ErrOperationSuperseded = errors.New("操作已被后续命令覆盖")

type startRequest struct{ reply chan error }
type stopRequest struct {
	reply chan error
	// keepLeftovers 只停止当前实例，不动上一实例残留的进程（配置重载替换 supervisor 时使用）。
	keepLeftovers bool
}
type restartRequest struct{ reply chan error }
type waitDependencyRequest struct{ reply chan error }
type dependencyFailedRequest struct {
	err   error
	reply chan error
}
type closeRequest struct{ reply chan struct{} }
type forceKillRequest struct{ reply chan struct{} }

// releaseLeftoversRequest 让事件循环交出上一实例残留的进程，之后由接替的 supervisor 负责。
type releaseLeftoversRequest struct{ reply chan *leftoverTree }
type adoptLeftoversRequest struct {
	tree  *leftoverTree
	reply chan struct{}
}

type processExitEvent struct {
	generation uint64
	exit       ProcessExit
}

type terminateResultEvent struct {
	generation uint64
	token      uint64
	err        error
}

type terminateTimeoutEvent struct {
	generation uint64
	token      uint64
}

type healthTimerEvent struct {
	generation uint64
	token      uint64
}

type healthResultEvent struct {
	generation uint64
	token      uint64
	err        error
}

// leftoversReapedEvent 停止时对主进程留下的进程的收尾已经结束。
type leftoversReapedEvent struct{ tree *leftoverTree }

type restartTimerEvent struct{ token uint64 }
type stableTimerEvent struct{ generation uint64 }

// ProcessSupervisor 串行拥有单个进程的全部运行期状态。
type ProcessSupervisor struct {
	spec     config.ProcessSpec
	runner   ProcessRunner
	prober   HealthProber
	registry *PidRegistry

	mailbox  chan any
	loopDone chan struct{}
	rootCtx  context.Context
	cancel   context.CancelFunc
	workers  sync.WaitGroup

	snapshot    atomic.Value // ProcessSnapshot
	probeActive atomic.Int32
	// startsRefused 控制器已开始关闭，不再启动任何实例（见 refuseStarts）。
	startsRefused atomic.Bool

	// 以下字段仅允许事件循环访问。
	phase      Phase
	desired    DesiredState
	health     HealthState
	generation uint64
	handle     *ProcessHandle
	// instanceCreateTime 当前实例主进程的操作系统创建时间，用于在它退出后确认哪些进程是它留下的。
	instanceCreateTime int64
	// leftover 上一实例的主进程退出后仍在运行的进程：下次启动前、或显式停止该进程时终止。
	leftover *leftoverTree
	// reaping 停止或重启流程正在等 leftover 退出（见 reapLeftovers）；期间没有实例，阶段保持 STOPPING。
	reaping      bool
	startedAt    time.Time
	updatedAt    time.Time
	restartCount int
	nextRestart  time.Time
	lastExit     *ExitInfo
	lastError    string
	healthFails  int

	restartSeq      uint64
	healthSeq       uint64
	terminateSeq    uint64
	restartTimer    *time.Timer
	healthTimer     *time.Timer
	stableTimer     *time.Timer
	terminateTimer  *time.Timer
	healthCancel    context.CancelFunc
	terminateCancel context.CancelFunc
	terminateRun    bool
	// terminateDone 在最近一次终止流程的 Terminate 返回后关闭。
	terminateDone  chan struct{}
	terminateGrace time.Duration
	// closeBudget Close 回收事件循环与工作协程的时限；构造后不再修改，独立字段便于测试调整。
	closeBudget   time.Duration
	manualRestart bool
	autoRestart   bool

	stopWaiters    []chan error
	restartWaiters []chan error
	startWaiters   []chan error

	rng *rand.Rand
}

func NewProcessSupervisor(spec config.ProcessSpec, runner ProcessRunner, prober HealthProber, registry *PidRegistry) *ProcessSupervisor {
	spec = spec.Clone()
	if runner == nil {
		runner = &OSProcessRunner{registry: registry}
	}
	if prober == nil {
		prober = NewNetworkHealthProber()
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &ProcessSupervisor{
		spec:           spec,
		runner:         runner,
		prober:         prober,
		registry:       registry,
		mailbox:        make(chan any, 64),
		loopDone:       make(chan struct{}),
		rootCtx:        ctx,
		cancel:         cancel,
		phase:          PhaseStopped,
		desired:        DesiredDown,
		health:         HealthDisabled,
		updatedAt:      time.Now(),
		terminateGrace: 10 * time.Second,
		closeBudget:    10 * time.Second,
		rng:            rand.New(rand.NewSource(time.Now().UnixNano())),
	}
	if spec.Health.Type != config.HealthDisabled {
		s.health = HealthUnknown
	}
	s.publish()
	go s.loop()
	return s
}

func (s *ProcessSupervisor) Spec() config.ProcessSpec { return s.spec.Clone() }

func (s *ProcessSupervisor) Snapshot() ProcessSnapshot {
	return s.snapshot.Load().(ProcessSnapshot)
}

// refuseStarts 使本 supervisor 从此不再启动实例；正在运行的实例不受影响，等停止请求到来时再停止。
//
// 关闭按依赖层逐层停止，下层要等上层停完才收到停止请求。在此之前它的旧实例可能退出：
// 已在进行的重启、退避到期和崩溃后的自动重启都会在关闭途中又拉起一个新实例，随后再停掉它。
func (s *ProcessSupervisor) refuseStarts() { s.startsRefused.Store(true) }

func (s *ProcessSupervisor) Start(ctx context.Context) error {
	return s.request(ctx, startRequest{reply: make(chan error, 1)})
}

// Stop 停止该进程：终止当前实例的进程树；实例的主进程早已自行退出时，终止它留下的进程。
func (s *ProcessSupervisor) Stop(ctx context.Context) error {
	return s.request(ctx, stopRequest{reply: make(chan error, 1)})
}

// stopInstance 只停止当前实例，不动上一实例残留的进程。
func (s *ProcessSupervisor) stopInstance(ctx context.Context) error {
	return s.request(ctx, stopRequest{reply: make(chan error, 1), keepLeftovers: true})
}

func (s *ProcessSupervisor) Restart(ctx context.Context) error {
	return s.request(ctx, restartRequest{reply: make(chan error, 1)})
}

func (s *ProcessSupervisor) waitForDependencies(ctx context.Context) error {
	return s.request(ctx, waitDependencyRequest{reply: make(chan error, 1)})
}

func (s *ProcessSupervisor) dependencyFailed(ctx context.Context, err error) error {
	return s.request(ctx, dependencyFailedRequest{err: err, reply: make(chan error, 1)})
}

func (s *ProcessSupervisor) request(ctx context.Context, request any) error {
	var reply chan error
	switch r := request.(type) {
	case startRequest:
		reply = r.reply
	case stopRequest:
		reply = r.reply
	case restartRequest:
		reply = r.reply
	case waitDependencyRequest:
		reply = r.reply
	case dependencyFailedRequest:
		reply = r.reply
	default:
		return fmt.Errorf("未知 supervisor 请求")
	}
	// 下面的 select 在 ctx 已结束、信箱又可写时会随机选一个，已经放弃的操作不能再有一半机会送达。
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.loopDone:
		return fmt.Errorf("supervisor 已关闭")
	case s.mailbox <- request:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.loopDone:
		return fmt.Errorf("supervisor 已关闭")
	case err := <-reply:
		return err
	}
}

func (s *ProcessSupervisor) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// 重复关闭直接返回。事件循环退出后信箱仍可写入（带缓冲），若不先判断，
	// 下面的请求可能被投进无人处理的信箱，白白等到各自的超时。
	select {
	case <-s.loopDone:
		return nil
	default:
	}
	// 正常停止尊重调用方预算，最多等待 30 秒。
	stopCtx, stopCancel := context.WithTimeout(ctx, 30*time.Second)
	defer stopCancel()
	if err := s.Stop(stopCtx); err != nil {
		slog.Warn("supervisor 关闭前停止进程失败，继续关闭", "name", s.spec.Name, "err", err)
		// 强杀必须使用新的独立预算，不能复用已经超时的 stopCtx。
		killCtx, killCancel := context.WithTimeout(context.Background(), 10*time.Second)
		s.forceKill(killCtx)
		killCancel()
	}

	// 最终资源回收使用独立短预算，确保调用方超时后也不会遗留事件循环。
	closeCtx, closeCancel := context.WithTimeout(context.Background(), s.closeBudget)
	defer closeCancel()
	reply := make(chan struct{}, 1)
	select {
	case <-s.loopDone:
		return nil
	case <-closeCtx.Done():
		return fmt.Errorf("发送关闭指令超时: %s", s.spec.Name)
	case s.mailbox <- closeRequest{reply: reply}:
	}
	select {
	case <-reply:
	case <-s.loopDone:
	case <-closeCtx.Done():
		return fmt.Errorf("等待 supervisor 关闭完成超时: %s", s.spec.Name)
	}

	done := make(chan struct{})
	go func() {
		s.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-closeCtx.Done():
		return fmt.Errorf("等待工作协程退出超时: %s", s.spec.Name)
	}
}

// Retire 让本 supervisor 退役：配置重载时该进程已被删除或配置有变化。
// 停止当前实例并关闭事件循环；调用后不得再使用本 supervisor。
//
// 上一实例残留的进程（主进程早已自行退出、但它启动的进程还在）按 sweepLeftovers 处理：
// true 时按停止流程就地终止（进程已被删除，之后不再有人管它们）；false 时原样返回，
// 由接替的 supervisor 在下次启动前或被停止时终止——重载不会顺手停掉一个它不打算重启的服务。
//
// 返回的 error 为 nil 表示当前实例已确认退出（必要时经强制终止）；非 nil 表示无法确认它已退出，
// 此时事件循环同样已关闭，该实例的 PID 记录保留在注册表中，留给下次控制器启动时清理。
//
// 唯一的例外是返回 errShuttingDown：等待期间控制器开始关闭，退役中止，本 supervisor 仍可使用。
// 已经发出的停止继续进行，由关闭流程接着等它完成。
func (s *ProcessSupervisor) Retire(ctx context.Context, sweepLeftovers bool) (*leftoverTree, error) {
	stop := s.stopInstance
	if sweepLeftovers {
		stop = s.Stop
	}
	stopErr := stop(ctx)
	if stopErr != nil && errors.Is(context.Cause(ctx), errShuttingDown) {
		return nil, errShuttingDown
	}
	if stopErr != nil {
		slog.Warn("进程未能按正常流程停止，将强制终止", "name", s.spec.Name, "displayName", s.spec.DisplayName, "err", stopErr)
	}
	var inherited *leftoverTree
	if !sweepLeftovers {
		inherited = s.releaseLeftovers()
	}
	closeErr := s.Close(ctx)
	if stopErr == nil {
		if closeErr != nil {
			slog.Warn("supervisor 资源回收未完成", "name", s.spec.Name, "err", closeErr)
		}
		return inherited, nil
	}
	if closeErr != nil {
		return inherited, fmt.Errorf("停止失败（%v），强制终止后仍无法确认实例已退出: %w", stopErr, closeErr)
	}
	// 事件循环已经结束，可以直接读取它的字段。
	if remaining := s.leftover.refresh(); len(remaining) > 0 {
		return inherited, s.leftoversSurvived(remaining)
	}
	// Close 返回 nil 说明等待实例退出的协程已经结束，即主进程确已退出；
	// 强制终止的路径不经过正常的退出处理，这里补上该实例的注册表清理。
	if s.registry != nil {
		if rec, ok := s.registry.Get(s.spec.Name); ok && rec.Pid > 0 {
			s.registry.Remove(s.spec.Name)
		}
	}
	return inherited, nil
}

// releaseLeftovers 让事件循环交出上一实例残留的进程（见 Retire）。有实例在运行时不做任何事。
func (s *ProcessSupervisor) releaseLeftovers() *leftoverTree {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	reply := make(chan *leftoverTree, 1)
	select {
	case <-s.loopDone:
		return nil
	case <-ctx.Done():
		return nil
	case s.mailbox <- releaseLeftoversRequest{reply: reply}:
	}
	select {
	case tree := <-reply:
		return tree
	case <-s.loopDone:
	case <-ctx.Done():
	}
	return nil
}

// adoptLeftovers 接管被替换的 supervisor 留下的残留进程，下次启动前会先终止它们。
func (s *ProcessSupervisor) adoptLeftovers(tree *leftoverTree) {
	if tree == nil {
		return
	}
	reply := make(chan struct{}, 1)
	select {
	case <-s.loopDone:
		return
	case s.mailbox <- adoptLeftoversRequest{tree: tree, reply: reply}:
	}
	select {
	case <-reply:
	case <-s.loopDone:
	}
}

func (s *ProcessSupervisor) loop() {
	defer close(s.loopDone)
	for {
		message := <-s.mailbox
		switch event := message.(type) {
		case startRequest:
			s.handleStart(event.reply)
		case stopRequest:
			s.handleStop(event)
		case restartRequest:
			s.handleRestart(event.reply)
		case waitDependencyRequest:
			s.handleWaitDependency(event.reply)
		case dependencyFailedRequest:
			s.handleDependencyFailed(event)
		case processExitEvent:
			s.handleExit(event)
		case terminateResultEvent:
			s.handleTerminateResult(event)
		case terminateTimeoutEvent:
			s.handleTerminateTimeout(event)
		case healthTimerEvent:
			s.handleHealthTimer(event)
		case healthResultEvent:
			s.handleHealthResult(event)
		case restartTimerEvent:
			s.handleRestartTimer(event)
		case leftoversReapedEvent:
			s.handleLeftoversReaped(event)
		case stableTimerEvent:
			if event.generation == s.generation && s.handle != nil && s.desired == DesiredUp && s.phase == PhaseRunning {
				s.restartCount = 0
				s.updatedAt = time.Now()
				s.publish()
			}
		case forceKillRequest:
			s.forceKillCurrent()
			event.reply <- struct{}{}
		case releaseLeftoversRequest:
			var released *leftoverTree
			if s.handle == nil {
				released, s.leftover = s.leftover, nil
				s.reaping = false
			}
			event.reply <- released
		case adoptLeftoversRequest:
			if s.handle == nil && s.leftover == nil {
				s.leftover = event.tree
			}
			event.reply <- struct{}{}
		case closeRequest:
			s.cancelAllTimers()
			s.cancel()
			event.reply <- struct{}{}
			return
		}
	}
}

// forceKill 通过事件循环强制终止当前实例的进程树（Stop 失败后的兜底清理）。
// 使用独立超时，避免事件循环繁忙或 ctx 已取消时清理流程中断。
func (s *ProcessSupervisor) forceKill(ctx context.Context) {
	reply := make(chan struct{}, 1)
	select {
	case <-s.loopDone:
		return
	case <-ctx.Done():
		return
	case s.mailbox <- forceKillRequest{reply: reply}:
	}
	select {
	case <-reply:
	case <-s.loopDone:
	case <-ctx.Done():
	}
}

// forceKillCurrent 强制终止当前实例的进程树。仅事件循环调用。
// 强杀操作通过 worker goroutine 异步执行，避免同步阻塞事件循环；
// 进程退出确认仍以 Wait goroutine 为准；Close 的 workers.Wait 会等待其结束。
func (s *ProcessSupervisor) forceKillCurrent() {
	if s.handle == nil {
		return // 正在收拾的残留进程由随后取消 rootCtx 改为强制终止，见 beginReaping
	}
	root := treeMember{pid: s.handle.PID, createTime: s.instanceCreateTime}
	slog.Warn("关闭流程兜底：强制终止进程", "name", s.spec.Name, "pid", root.pid)
	s.cancelHealth()
	s.cancelTerminate()
	s.terminateRun = false
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		killProcessTree(root)
	}()
}

func (s *ProcessSupervisor) handleWaitDependency(reply chan error) {
	if !s.spec.Enabled {
		reply <- fmt.Errorf("进程 %s 已禁用", s.spec.Name)
		return
	}
	if s.handle == nil && (s.phase == PhaseStopped || s.phase == PhaseFailed || s.phase == PhaseWaitingDependency) {
		transitioned := s.phase != PhaseWaitingDependency
		s.desired = DesiredUp
		s.phase = PhaseWaitingDependency
		s.lastError = ""
		s.updatedAt = time.Now()
		s.publish()
		if transitioned {
			slog.Info("进程正在等待依赖就绪", "name", s.spec.Name, "displayName", s.spec.DisplayName, "dependencies", s.spec.Dependencies)
		}
	}
	reply <- nil
}

func (s *ProcessSupervisor) handleDependencyFailed(request dependencyFailedRequest) {
	if s.handle == nil && s.phase == PhaseWaitingDependency {
		s.phase = PhaseFailed
		s.lastError = request.err.Error()
		s.updatedAt = time.Now()
		s.publish()
		slog.Warn("进程依赖启动失败", "name", s.spec.Name, "displayName", s.spec.DisplayName, "err", request.err)
	}
	request.reply <- nil
}

func (s *ProcessSupervisor) handleStart(reply chan error) {
	if !s.spec.Enabled {
		reply <- fmt.Errorf("进程 %s 已禁用", s.spec.Name)
		return
	}
	s.desired = DesiredUp
	s.manualRestart = false
	s.autoRestart = false
	s.cancelRestartTimer()
	s.restartCount = 0
	s.failWaiters(&s.restartWaiters, ErrOperationSuperseded)

	switch s.phase {
	case PhaseRunning, PhaseStarting:
		s.publish() // 重试计数已归零
		reply <- nil
	case PhaseStopping:
		s.startWaiters = append(s.startWaiters, reply)
	case PhaseStopFailed:
		reply <- fmt.Errorf("进程 %s 上次停止失败: %s", s.spec.Name, s.lastError)
	default:
		reply <- s.beginStart()
	}
}

func (s *ProcessSupervisor) handleStop(request stopRequest) {
	reply := request.reply
	s.desired = DesiredDown
	s.manualRestart = false
	s.autoRestart = false
	s.cancelRestartTimer()
	s.cancelHealth()
	s.failWaiters(&s.restartWaiters, ErrOperationSuperseded)
	s.failWaiters(&s.startWaiters, ErrOperationSuperseded)

	s.stopWaiters = append(s.stopWaiters, reply)
	if s.handle != nil {
		s.beginTerminate()
		return
	}
	if s.reaping {
		return // 前一次停止正在收尾，结束时一并应答
	}
	s.lastError = ""
	if !request.keepLeftovers && s.leftover != nil {
		// 没有实例在运行，但上一实例的主进程自行退出时可能留下了进程（典型的是启动脚本拉起的真实服务）。
		// 停止就是要让这个进程的一切都停下来，否则端口和文件仍被占着。
		if len(s.leftover.refresh()) > 0 {
			s.phase = PhaseStopping
			s.updatedAt = time.Now()
			s.publish()
			s.stopLeftovers()
			return
		}
		s.dropLeftovers()
	}
	s.finishStop(nil)
}

// finishStop 进入 STOPPED 并应答停止请求。err 非空表示实例已退出，但它留下的进程未能全部终止。
func (s *ProcessSupervisor) finishStop(err error) {
	s.phase = PhaseStopped
	s.nextRestart = time.Time{}
	s.lastError = ""
	if err != nil {
		s.lastError = err.Error()
	}
	s.updatedAt = time.Now()
	s.publish()
	// 先发布状态再应答：调用方收到结果后紧接着就会查询状态，不能还看到 STOPPING 与旧 PID。
	s.completeWaiters(&s.stopWaiters, err)
}

func (s *ProcessSupervisor) handleRestart(reply chan error) {
	if !s.spec.Enabled {
		reply <- fmt.Errorf("进程 %s 已禁用", s.spec.Name)
		return
	}
	s.desired = DesiredUp
	s.restartCount = 0
	s.cancelRestartTimer()
	s.cancelHealth()
	s.failWaiters(&s.startWaiters, ErrOperationSuperseded)
	if s.handle == nil {
		if s.reaping {
			s.startWaiters = append(s.startWaiters, reply) // 收尾结束后再启动
			return
		}
		reply <- s.beginStart()
		return
	}
	s.manualRestart = true
	s.autoRestart = false
	s.restartWaiters = append(s.restartWaiters, reply)
	s.beginTerminate()
}

func (s *ProcessSupervisor) beginStart() error {
	if s.startsRefused.Load() {
		return s.refuseStart()
	}
	s.cancelHealth()
	s.generation++
	s.phase = PhaseStarting
	s.healthFails = 0
	s.health = HealthDisabled
	if s.spec.Health.Type != config.HealthDisabled {
		s.health = HealthUnknown
	}
	s.nextRestart = time.Time{}
	s.lastError = ""
	s.updatedAt = time.Now()
	s.publish()
	slog.Info("准备启动进程",
		"name", s.spec.Name,
		"displayName", s.spec.DisplayName,
		"generation", s.generation,
		"command", s.spec.Exec.Command,
		"workingDirectory", s.spec.Exec.WorkingDir,
		"visibleConsole", s.spec.Exec.VisibleConsole,
		"restartPolicy", s.spec.Restart.Policy)

	s.sweepLeftovers("启动前终止上一实例残留的进程")
	if s.startsRefused.Load() { // 终止残留进程可能花了几秒
		return s.refuseStart()
	}
	handle, err := s.runner.Start(s.spec, s.generation)
	if err != nil {
		slog.Error("启动进程命令失败", "name", s.spec.Name, "displayName", s.spec.DisplayName, "generation", s.generation, "err", err)
		s.lastError = err.Error()
		if s.desired == DesiredUp && s.canRestart() {
			s.scheduleBackoff()
		} else {
			s.phase = PhaseFailed
			s.updatedAt = time.Now()
			s.publish()
		}
		return err
	}
	s.handle = handle
	// 优先用启动时读到的创建时间：主进程可能很快就退出，现在再读就读不到了。
	if s.instanceCreateTime = handle.createTime; s.instanceCreateTime == 0 {
		s.instanceCreateTime = processCreateTime(handle.PID)
	}
	s.startedAt = time.Now()
	slog.Info("进程命令已启动", "name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", handle.PID, "generation", s.generation)
	if s.registry != nil {
		s.registry.RecordProcess(s.spec.Name, handle.PID, s.generation, launchFingerprint(s.spec))
	}
	if s.spec.Health.Type == config.HealthDisabled {
		s.phase = PhaseRunning
		s.scheduleStableReset()
		slog.Info("进程已进入运行状态（未配置健康检查）", "name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", handle.PID)
	} else {
		s.scheduleHealth(s.spec.Health.InitialDelay)
		slog.Info("等待进程健康检查",
			"name", s.spec.Name,
			"displayName", s.spec.DisplayName,
			"pid", handle.PID,
			"healthType", s.spec.Health.Type,
			"initialDelay", s.spec.Health.InitialDelay,
			"startPeriod", s.spec.Health.StartPeriod)
	}
	s.updatedAt = time.Now()
	s.publish()

	s.workers.Add(1)
	go func(handle *ProcessHandle) {
		defer s.workers.Done()
		exit := handle.Wait()
		s.emit(processExitEvent{generation: handle.Generation, exit: exit})
	}(handle)
	return nil
}

// refuseStart 控制器正在关闭时代替启动：放弃所有重启意图，进入 STOPPED。
func (s *ProcessSupervisor) refuseStart() error {
	s.desired = DesiredDown
	s.manualRestart, s.autoRestart = false, false
	s.phase = PhaseStopped
	s.nextRestart = time.Time{}
	s.updatedAt = time.Now()
	s.publish()
	slog.Info("控制器正在关闭，不再启动进程", "name", s.spec.Name, "displayName", s.spec.DisplayName)
	return errShuttingDown
}

func (s *ProcessSupervisor) beginTerminate() {
	if s.handle == nil || s.terminateRun {
		return
	}
	s.phase = PhaseStopping
	s.terminateRun = true
	s.cancelHealth()
	s.updatedAt = time.Now()
	s.publish()
	handle := s.handle
	slog.Info("准备停止进程", "name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", handle.PID, "generation", handle.Generation)
	s.terminateSeq++
	token := s.terminateSeq
	timeout := s.spec.Shutdown.Timeout + s.terminateGrace
	ctx, cancel := context.WithTimeout(s.rootCtx, timeout)
	s.terminateCancel = cancel
	s.terminateTimer = time.AfterFunc(timeout, func() {
		s.emit(terminateTimeoutEvent{generation: handle.Generation, token: token})
	})
	done := make(chan struct{})
	s.terminateDone = done
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer cancel()
		err := s.runner.Terminate(ctx, s.spec, handle)
		close(done)
		s.emit(terminateResultEvent{generation: handle.Generation, token: token, err: err})
	}()
}

func (s *ProcessSupervisor) handleTerminateResult(event terminateResultEvent) {
	if event.generation != s.generation || event.token != s.terminateSeq || !s.terminateRun || s.handle == nil || s.handle.Generation != event.generation {
		return
	}
	if event.err == nil {
		return // Wait 事件是停止成功的唯一依据。
	}
	s.cancelTerminate()
	s.terminateRun = false
	s.manualRestart = false
	// autoRestart 保留：健康检查触发的重启没能终止实例，它之后若自行退出，仍要接着完成这次重启。
	s.phase = PhaseStopFailed
	s.lastError = event.err.Error()
	s.updatedAt = time.Now()
	s.publish()
	s.failWaiters(&s.stopWaiters, event.err)
	s.failWaiters(&s.restartWaiters, event.err)
	s.failWaiters(&s.startWaiters, event.err)
}

func (s *ProcessSupervisor) handleTerminateTimeout(event terminateTimeoutEvent) {
	if event.generation != s.generation || event.token != s.terminateSeq || !s.terminateRun || s.handle == nil || s.handle.Generation != event.generation {
		return
	}
	err := fmt.Errorf("等待进程退出超时: pid=%d", s.handle.PID)
	s.cancelTerminate()
	s.terminateRun = false
	s.manualRestart = false
	// autoRestart 保留：健康检查触发的重启没能终止实例，它之后若自行退出，仍要接着完成这次重启。
	s.phase = PhaseStopFailed
	s.lastError = err.Error()
	s.updatedAt = time.Now()
	s.publish()
	s.failWaiters(&s.stopWaiters, err)
	s.failWaiters(&s.restartWaiters, err)
	s.failWaiters(&s.startWaiters, err)
}

func (s *ProcessSupervisor) handleExit(event processExitEvent) {
	if event.generation != s.generation || s.handle == nil || s.handle.Generation != event.generation {
		return
	}
	stopFailed := s.phase == PhaseStopFailed
	expected := s.phase == PhaseStopping || stopFailed
	exitedPID := s.handle.PID
	s.cancelHealth()
	s.cancelStableTimer()
	s.cancelTerminate()
	// 记下主进程身后还活着的进程：停止要等它们也退出才算完成，其余情况（意外退出、重启）都可能紧接着拉起新实例。
	s.recordLeftovers(exitedPID, expected)
	s.handle = nil
	s.instanceCreateTime = 0
	s.terminateRun = false
	s.lastExit = &ExitInfo{Code: event.exit.Code, At: time.Now(), Expected: expected}
	s.startedAt = time.Time{}
	s.healthFails = 0
	if s.spec.Health.Type == config.HealthDisabled {
		s.health = HealthDisabled
	} else {
		s.health = HealthUnknown
	}
	if expected {
		slog.Info("进程已停止", "name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", exitedPID, "exitCode", event.exit.Code)
	} else {
		attrs := []any{"name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", exitedPID, "exitCode", event.exit.Code}
		if event.exit.Err != nil {
			attrs = append(attrs, "err", event.exit.Err)
		}
		slog.Warn("进程意外退出", attrs...)
	}

	if s.desired == DesiredDown {
		s.failWaiters(&s.restartWaiters, ErrOperationSuperseded)
		s.failWaiters(&s.startWaiters, ErrOperationSuperseded)
		if s.leftover == nil {
			s.finishStop(nil)
			return
		}
		s.phase = PhaseStopping
		s.lastError = ""
		s.updatedAt = time.Now()
		s.publish()
		s.reapLeftovers()
		return
	}
	// 停止之后又收到了启动或重启：实例确已退出，停止的调用方不必再等新实例启动。
	s.completeWaiters(&s.stopWaiters, nil)

	if s.startsRefused.Load() {
		if !expected {
			s.lastError = fmt.Sprintf("进程退出，退出码 %d", event.exit.Code)
		}
		err := s.refuseStart()
		s.failWaiters(&s.restartWaiters, err)
		s.failWaiters(&s.startWaiters, err)
		return
	}
	if expected && s.leftover != nil && (s.manualRestart || len(s.startWaiters) > 0) {
		// 重启与停止同等对待旧实例：主进程先退出时，它的子进程可能还在收尾（写盘、释放端口），
		// 直接启动会把它们立即强制终止。收尾结束后再启动并应答，见 handleLeftoversReaped。
		s.manualRestart = false
		s.startWaiters = append(s.startWaiters, s.restartWaiters...)
		s.restartWaiters = nil
		s.phase = PhaseStopping
		s.lastError = ""
		s.updatedAt = time.Now()
		s.publish()
		s.reapLeftovers()
		return
	}
	if s.manualRestart {
		s.manualRestart = false
		err := s.beginStart()
		s.completeWaiters(&s.restartWaiters, err)
		return
	}
	if len(s.startWaiters) > 0 {
		err := s.beginStart()
		s.completeWaiters(&s.startWaiters, err)
		return
	}
	// 此前没能终止的实例现在才退出，而期望状态仍是 UP：无论是健康检查触发的重启、手动 restart，
	// 还是被告知“上次停止失败”的 start，要的都是一个新实例。退出由终止请求引起，退出码不代表任务正常结束。
	if s.autoRestart || (stopFailed && s.canRestart()) {
		s.autoRestart = false
		s.scheduleBackoff()
		return
	}

	normal := event.exit.Code == 0
	if normal && s.spec.Restart.Policy != config.RestartAlways {
		slog.Info("进程正常退出，当前重启策略不执行重启", "name", s.spec.Name, "restartPolicy", s.spec.Restart.Policy)
		s.desired = DesiredDown
		s.phase = PhaseStopped
		s.lastError = ""
		s.updatedAt = time.Now()
		s.publish()
		return
	}
	s.lastError = fmt.Sprintf("进程退出，退出码 %d", event.exit.Code)
	if s.canRestart() {
		s.scheduleBackoff()
		return
	}
	s.phase = PhaseFailed
	s.updatedAt = time.Now()
	s.publish()
}

// recordLeftovers 在主进程退出时记下它的进程树中仍在运行的成员，并同步到 PID 注册表。仅事件循环调用。
func (s *ProcessSupervisor) recordLeftovers(leaderPID int, expected bool) {
	s.leftover = nil
	members := collectLeftoverMembers(leaderPID, s.instanceCreateTime)
	if len(members) == 0 {
		if s.registry != nil {
			s.registry.Remove(s.spec.Name)
		}
		return
	}
	s.leftover = &leftoverTree{leaderPID: leaderPID, leaderCreateTime: s.instanceCreateTime, members: members}
	if s.registry != nil {
		s.registry.RecordLeftovers(s.spec.Name, members)
	}
	pids := make([]int, 0, len(members))
	for _, member := range members {
		pids = append(pids, member.pid)
	}
	if expected {
		// 停止或重启途中：停止完成前（见 reapLeftovers）、新实例启动前（见 sweepLeftovers）会确认它们已经退出。
		slog.Info("主进程已退出，其子进程尚未全部退出", "name", s.spec.Name, "pid", leaderPID, "leftoverPids", pids)
		return
	}
	slog.Warn("主进程已退出，但它启动的子进程仍在运行；再次启动或停止该进程时会终止它们",
		"name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", leaderPID, "leftoverPids", pids)
}

// reapLeftovers 收拾停止或重启时主进程先退出、它启动的进程还在运行的情况：等它们自行收尾，超过 leftoverTreeGrace
// 仍存活的强制终止，结束后才算停止完成。配置了 shutdown.command 时很常见：命令只让主进程退出。
// 在工作协程中进行，不占用事件循环；期间登记保留，控制器此时异常退出也能由下次启动时的清理接手。
func (s *ProcessSupervisor) reapLeftovers() {
	terminated := s.terminateDone
	s.beginReaping(func(ctx context.Context, tree *leftoverTree) {
		// 终止流程可能正在收拾同一棵进程树，等它结束再看还剩什么，避免重复发送终止信号。
		<-terminated
		tree.reap(ctx)
	})
}

// stopLeftovers 在显式停止该进程（stop、stop-all、关闭控制器、从配置中删除）时终止上一实例残留的进程，
// 与停止一个运行中的实例同等对待：按 shutdown 配置进行。同样在工作协程中进行，
// 使关闭预算用完时的强制终止不必等优雅等待结束。
func (s *ProcessSupervisor) stopLeftovers() {
	s.beginReaping(func(ctx context.Context, tree *leftoverTree) {
		s.terminateLeftovers(ctx, tree, "停止进程：终止上一实例残留的进程", true)
	})
}

// beginReaping 在工作协程中执行 work 收拾 leftover，结束后以 leftoversReapedEvent 通知事件循环。
// supervisor 关闭时 rootCtx 取消，work 不再等待而立即强制终止；Close 会等它结束。
func (s *ProcessSupervisor) beginReaping(work func(context.Context, *leftoverTree)) {
	tree := s.leftover
	s.reaping = true
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		work(s.rootCtx, tree)
		s.emit(leftoversReapedEvent{tree: tree})
	}()
}

// dropLeftovers 在确认残留进程都已退出后移除它们的登记。
func (s *ProcessSupervisor) dropLeftovers() {
	s.leftover = nil
	if s.registry != nil {
		s.registry.Remove(s.spec.Name)
	}
}

func (s *ProcessSupervisor) handleLeftoversReaped(event leftoversReapedEvent) {
	if !s.reaping || s.leftover != event.tree {
		return
	}
	s.reaping = false
	var err error
	if remaining := event.tree.refresh(); len(remaining) > 0 {
		err = s.leftoversSurvived(remaining)
	} else {
		s.dropLeftovers()
	}
	if s.desired == DesiredDown {
		s.finishStop(err)
		return
	}
	// 旧实例是为重启而停止的，或收尾期间又收到了启动、重启。
	s.completeWaiters(&s.stopWaiters, err)
	startErr := s.beginStart()
	s.completeWaiters(&s.startWaiters, startErr)
}

func (s *ProcessSupervisor) leftoversSurvived(remaining []int) error {
	slog.Error("上一实例残留的进程未能终止", "name", s.spec.Name, "displayName", s.spec.DisplayName, "leftoverPids", remaining)
	return fmt.Errorf("上一实例残留的进程未能终止: pid=%v", remaining)
}

// sweepLeftovers 在启动新实例之前终止上一实例残留的进程。仅事件循环调用。
// 这些进程只是崩溃现场的残余：通常立即退出，不响应终止信号的等待 leftoverTreeGrace 后强制终止。
// occasion 是写入日志的说明。
func (s *ProcessSupervisor) sweepLeftovers(occasion string) {
	leftover := s.leftover
	s.leftover = nil
	if leftover == nil {
		return
	}
	if s.registry != nil {
		defer s.registry.Remove(s.spec.Name)
	}
	if remaining := s.terminateLeftovers(s.rootCtx, leftover, occasion, false); len(remaining) > 0 {
		slog.Error("上一实例残留的进程未能终止，新实例可能因端口或文件被占用而启动失败",
			"name", s.spec.Name, "leftoverPids", remaining)
	}
}

// terminateLeftovers 终止 leftover 中仍存活的进程，返回未能终止的 PID。ctx 取消时不再等待，直接强制终止。
// graceful 为 false 时只给 leftoverTreeGrace 的短宽限；为 true 时按该进程的 shutdown 配置优雅停止。
func (s *ProcessSupervisor) terminateLeftovers(ctx context.Context, leftover *leftoverTree, occasion string, graceful bool) []int {
	alive := leftover.refresh()
	if len(alive) == 0 {
		return nil
	}
	slog.Warn(occasion, "name", s.spec.Name, "displayName", s.spec.DisplayName,
		"previousPid", leftover.leaderPID, "leftoverPids", alive)
	grace := leftoverTreeGrace
	if graceful {
		grace = s.requestLeftoverShutdown(ctx, leftover)
	}
	return leftover.terminate(ctx, grace)
}

// requestLeftoverShutdown 按 shutdown 配置请求残留进程优雅退出，返回随后发送终止信号时应保留的宽限。
// 规则与停止运行中的实例一致（见 OSProcessRunner.Terminate）：shutdown.timeout 是优雅退出的总时长，
// 配置了 shutdown.command 时由命令及其后的等待共用，未配置时留给终止信号之后的等待。
func (s *ProcessSupervisor) requestLeftoverShutdown(ctx context.Context, leftover *leftoverTree) time.Duration {
	timeout := s.spec.Shutdown.Timeout
	if s.spec.Shutdown.Command == "" {
		return timeout
	}
	gracefulDeadline := time.Now().Add(timeout)
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	requested := runShutdownCommand(commandCtx, s.spec, s.registry)
	cancel()
	if !requested {
		// 关闭请求没有发出，继续等只会白等：把剩余的优雅时长留给终止信号之后。
		return max(time.Until(gracefulDeadline), postCommandSignalGrace)
	}
	waitTreeGone(ctx, func() bool { return len(leftover.alivePids()) > 0 }, time.Until(gracefulDeadline))
	return postCommandSignalGrace
}

func (s *ProcessSupervisor) scheduleHealth(delay time.Duration) {
	s.cancelHealthTimer()
	s.healthSeq++
	token := s.healthSeq
	generation := s.generation
	s.healthTimer = time.AfterFunc(delay, func() {
		s.emit(healthTimerEvent{generation: generation, token: token})
	})
}

func (s *ProcessSupervisor) handleHealthTimer(event healthTimerEvent) {
	if event.generation != s.generation || event.token != s.healthSeq || s.handle == nil || s.desired != DesiredUp || (s.phase != PhaseStarting && s.phase != PhaseRunning) {
		return
	}
	s.healthTimer = nil
	// 允许一个旧 generation 的探测与当前探测短暂重叠，但全局最多保留两个，
	// 防止不响应 context 的实现随定时器和重启无限泄漏 goroutine。
	if active := s.probeActive.Add(1); active > 2 {
		s.probeActive.Add(-1)
		s.handleHealthResult(healthResultEvent{
			generation: event.generation,
			token:      event.token,
			err:        fmt.Errorf("仍有健康检查未退出"),
		})
		return
	}
	// 探测使用独立超时 context，不挂在 rootCtx 上：即使探测实现未及时响应取消，
	// 外层 goroutine 也会在超时后带着 ctx.Err 返回，不会阻塞 Close 的 workers.Wait。
	// probeActive 为不响应取消的实现提供有界隔离。
	ctx, cancel := context.WithTimeout(context.Background(), s.spec.Health.Timeout)
	s.healthCancel = cancel
	s.workers.Add(1)
	go func(generation uint64) {
		defer s.workers.Done()
		result := make(chan error, 1)
		go func() {
			err := s.prober.Probe(ctx, s.spec.Health)
			s.probeActive.Add(-1)
			result <- err
		}()
		var err error
		select {
		case err = <-result:
		case <-ctx.Done():
			err = ctx.Err()
		}
		cancel()
		s.emit(healthResultEvent{generation: generation, token: event.token, err: err})
	}(event.generation)
}

func (s *ProcessSupervisor) handleHealthResult(event healthResultEvent) {
	if event.generation != s.generation || event.token != s.healthSeq || s.handle == nil || s.desired != DesiredUp || (s.phase != PhaseStarting && s.phase != PhaseRunning) {
		return
	}
	s.healthCancel = nil
	if event.err == nil {
		wasStarting := s.phase == PhaseStarting
		s.healthFails = 0
		s.health = HealthHealthy
		s.phase = PhaseRunning
		s.lastError = ""
		s.updatedAt = time.Now()
		s.publish()
		if wasStarting {
			slog.Info("进程健康检查通过，已就绪", "name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", s.handle.PID, "healthType", s.spec.Health.Type)
			s.scheduleStableReset()
		}
		s.scheduleHealth(s.spec.Health.Interval)
		return
	}
	if s.withinStartPeriod() {
		// 启动宽限期内、尚未通过过检查的实例：失败不计入阈值，也就不会因为启动慢而被判定为不健康并重启。
		// 宽限期结束后仍未就绪的，从那时起才按 failureThreshold 计数。
		s.lastError = event.err.Error()
		slog.Info("进程尚未就绪（启动宽限期内，失败不计入阈值）", "name", s.spec.Name, "pid", s.handle.PID,
			"startPeriod", s.spec.Health.StartPeriod, "elapsed", time.Since(s.startedAt).Round(time.Second), "err", event.err)
		s.updatedAt = time.Now()
		s.publish()
		s.scheduleHealth(s.spec.Health.Interval)
		return
	}
	s.healthFails++
	s.lastError = event.err.Error()
	if s.healthFails < s.spec.Health.FailureThreshold {
		// 未达到失败阈值时保持原有健康状态：尚未通过检查的实例仍是 UNKNOWN，
		// 已经 HEALTHY 的实例不因一次抖动变为未就绪（否则依赖方会被卡住一个探测周期，
		// 状态上也分不清“从未探测成功”和“偶发失败”）。本次失败原因记录在 lastError 中。
		if s.phase == PhaseStarting {
			slog.Info("进程尚未就绪，将继续健康检查", "name", s.spec.Name, "pid", s.handle.PID, "attempt", s.healthFails, "threshold", s.spec.Health.FailureThreshold, "err", event.err)
		} else {
			slog.Warn("进程健康检查失败，尚未达到失败阈值", "name", s.spec.Name, "pid", s.handle.PID, "attempt", s.healthFails, "threshold", s.spec.Health.FailureThreshold, "err", event.err)
		}
		s.updatedAt = time.Now()
		s.publish()
		s.scheduleHealth(s.spec.Health.Interval)
		return
	}
	s.health = HealthUnhealthy
	slog.Warn("进程健康检查连续失败", "name", s.spec.Name, "displayName", s.spec.DisplayName, "pid", s.handle.PID, "failures", s.healthFails, "err", event.err)
	if s.spec.Restart.Policy == config.RestartNever {
		// never 策略只报告不健康，不主动杀死仍在运行的进程，并继续探测以允许恢复。
		s.phase = PhaseRunning
		s.updatedAt = time.Now()
		s.publish()
		s.scheduleHealth(s.spec.Health.Interval)
		return
	}
	s.autoRestart = true
	s.updatedAt = time.Now()
	s.publish()
	s.beginTerminate()
}

// withinStartPeriod 判断当前实例是否仍处于启动宽限期：自启动起未满 health.startPeriod，
// 且还没有通过过任何一次健康检查（首次通过后阶段即变为 RUNNING，此后的失败照常计数）。
func (s *ProcessSupervisor) withinStartPeriod() bool {
	return s.phase == PhaseStarting && s.spec.Health.StartPeriod > 0 && time.Since(s.startedAt) < s.spec.Health.StartPeriod
}

func (s *ProcessSupervisor) canRestart() bool {
	if s.desired != DesiredUp || s.spec.Restart.Policy == config.RestartNever {
		return false
	}
	return s.spec.Restart.MaxAttempts < 0 || s.restartCount < s.spec.Restart.MaxAttempts
}

func (s *ProcessSupervisor) scheduleBackoff() {
	if !s.canRestart() {
		s.phase = PhaseFailed
		s.nextRestart = time.Time{}
		s.updatedAt = time.Now()
		s.publish()
		slog.Error("进程已达到重启上限", "name", s.spec.Name, "displayName", s.spec.DisplayName, "restartCount", s.restartCount, "maxAttempts", s.spec.Restart.MaxAttempts)
		return
	}
	s.restartCount++
	exponent := float64(s.restartCount - 1)
	delayFloat := float64(s.spec.Restart.InitialDelay) * math.Pow(s.spec.Restart.Multiplier, exponent)
	var delay time.Duration
	if math.IsInf(delayFloat, 1) || delayFloat >= float64(s.spec.Restart.MaxDelay) {
		delay = s.spec.Restart.MaxDelay
	} else {
		delay = time.Duration(delayFloat)
	}
	if jitter := s.spec.Restart.Jitter; jitter > 0 {
		factor := 1 + ((s.rng.Float64()*2)-1)*jitter
		delay = time.Duration(float64(delay) * factor)
	}
	if delay < time.Millisecond {
		delay = time.Millisecond
	}
	s.cancelRestartTimer()
	s.phase = PhaseBackoff
	s.nextRestart = time.Now().Add(delay)
	s.updatedAt = time.Now()
	s.restartSeq++
	token := s.restartSeq
	s.restartTimer = time.AfterFunc(delay, func() { s.emit(restartTimerEvent{token: token}) })
	s.publish()
	slog.Info("已安排自动重启", "name", s.spec.Name, "displayName", s.spec.DisplayName, "restartCount", s.restartCount, "delay", delay, "nextRestartAt", s.nextRestart)
}

func (s *ProcessSupervisor) handleRestartTimer(event restartTimerEvent) {
	if event.token != s.restartSeq || s.phase != PhaseBackoff || s.desired != DesiredUp {
		return
	}
	s.restartTimer = nil
	slog.Info("开始执行自动重启", "name", s.spec.Name, "displayName", s.spec.DisplayName, "restartCount", s.restartCount)
	_ = s.beginStart()
}

func (s *ProcessSupervisor) scheduleStableReset() {
	s.cancelStableTimer()
	if s.spec.Restart.ResetAfter <= 0 {
		return
	}
	generation := s.generation
	s.stableTimer = time.AfterFunc(s.spec.Restart.ResetAfter, func() {
		s.emit(stableTimerEvent{generation: generation})
	})
}

func (s *ProcessSupervisor) emit(event any) {
	select {
	case <-s.loopDone:
	case s.mailbox <- event:
	}
}

func (s *ProcessSupervisor) publish() {
	pid := -1
	if s.handle != nil {
		pid = s.handle.PID
	}
	snapshot := ProcessSnapshot{
		Name:          s.spec.Name,
		DisplayName:   s.spec.DisplayName,
		Enabled:       s.spec.Enabled,
		Phase:         s.phase,
		DesiredState:  s.desired,
		Health:        s.health,
		PID:           pid,
		Generation:    s.generation,
		StartedAt:     s.startedAt,
		UpdatedAt:     s.updatedAt,
		RestartCount:  s.restartCount,
		NextRestartAt: s.nextRestart,
		LastExit:      cloneExitInfo(s.lastExit),
		LastError:     s.lastError,
	}
	s.snapshot.Store(snapshot)
}

func cloneExitInfo(info *ExitInfo) *ExitInfo {
	if info == nil {
		return nil
	}
	copy := *info
	return &copy
}

func (s *ProcessSupervisor) completeWaiters(waiters *[]chan error, err error) {
	for _, waiter := range *waiters {
		waiter <- err
	}
	*waiters = nil
}

func (s *ProcessSupervisor) failWaiters(waiters *[]chan error, err error) {
	s.completeWaiters(waiters, err)
}

func (s *ProcessSupervisor) cancelRestartTimer() {
	s.restartSeq++
	if s.restartTimer != nil {
		s.restartTimer.Stop()
		s.restartTimer = nil
	}
	s.nextRestart = time.Time{}
}

func (s *ProcessSupervisor) cancelHealthTimer() {
	if s.healthTimer != nil {
		s.healthTimer.Stop()
		s.healthTimer = nil
	}
}

func (s *ProcessSupervisor) cancelStableTimer() {
	if s.stableTimer != nil {
		s.stableTimer.Stop()
		s.stableTimer = nil
	}
}

func (s *ProcessSupervisor) cancelHealth() {
	s.healthSeq++
	s.cancelHealthTimer()
	if s.healthCancel != nil {
		s.healthCancel()
		s.healthCancel = nil
	}
}

func (s *ProcessSupervisor) cancelTerminate() {
	if s.terminateTimer != nil {
		s.terminateTimer.Stop()
		s.terminateTimer = nil
	}
	if s.terminateCancel != nil {
		s.terminateCancel()
		s.terminateCancel = nil
	}
}

func (s *ProcessSupervisor) cancelAllTimers() {
	s.cancelRestartTimer()
	s.cancelHealth()
	s.cancelStableTimer()
	s.cancelTerminate()
}
