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
type stopRequest struct{ reply chan error }
type restartRequest struct{ reply chan error }
type waitDependencyRequest struct{ reply chan error }
type dependencyFailedRequest struct {
	err   error
	reply chan error
}
type closeRequest struct{ reply chan struct{} }
type forceKillRequest struct{ reply chan struct{} }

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

	// 以下字段仅允许事件循环访问。
	phase        Phase
	desired      DesiredState
	health       HealthState
	generation   uint64
	handle       *ProcessHandle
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
	terminateGrace  time.Duration
	manualRestart   bool
	autoRestart     bool

	stopWaiters    []chan error
	restartWaiters []chan error
	startWaiters   []chan error

	rng *rand.Rand
}

func NewProcessSupervisor(spec config.ProcessSpec, runner ProcessRunner, prober HealthProber, registry *PidRegistry) *ProcessSupervisor {
	spec = spec.Clone()
	if runner == nil {
		runner = NewOSProcessRunner()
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

func (s *ProcessSupervisor) Start(ctx context.Context) error {
	return s.request(ctx, startRequest{reply: make(chan error, 1)})
}

func (s *ProcessSupervisor) Stop(ctx context.Context) error {
	return s.request(ctx, stopRequest{reply: make(chan error, 1)})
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
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 10*time.Second)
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

func (s *ProcessSupervisor) loop() {
	defer close(s.loopDone)
	for {
		message := <-s.mailbox
		switch event := message.(type) {
		case startRequest:
			s.handleStart(event.reply)
		case stopRequest:
			s.handleStop(event.reply)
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
		case stableTimerEvent:
			if event.generation == s.generation && s.handle != nil && s.desired == DesiredUp && s.phase == PhaseRunning {
				s.restartCount = 0
				s.updatedAt = time.Now()
				s.publish()
			}
		case forceKillRequest:
			s.forceKillCurrent()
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
	case <-ctx.Done():
	}
}

// forceKillCurrent 强制终止当前实例的进程树。仅事件循环调用。
// 强杀操作通过 worker goroutine 异步执行，避免同步阻塞事件循环；
// 进程退出确认仍以 Wait goroutine 为准；Close 的 workers.Wait 会等待其结束。
func (s *ProcessSupervisor) forceKillCurrent() {
	if s.handle == nil {
		return
	}
	pid := s.handle.PID
	slog.Warn("关闭流程兜底：强制终止进程", "name", s.spec.Name, "pid", pid)
	s.cancelHealth()
	s.cancelTerminate()
	s.terminateRun = false
	s.workers.Add(1)
	go func(targetPID int) {
		defer s.workers.Done()
		killProcessTreeByPid(targetPID)
	}(pid)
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
		reply <- nil
	case PhaseStopping:
		s.startWaiters = append(s.startWaiters, reply)
	case PhaseStopFailed:
		reply <- fmt.Errorf("进程 %s 上次停止失败: %s", s.spec.Name, s.lastError)
	default:
		reply <- s.beginStart()
	}
}

func (s *ProcessSupervisor) handleStop(reply chan error) {
	s.desired = DesiredDown
	s.manualRestart = false
	s.autoRestart = false
	s.cancelRestartTimer()
	s.cancelHealth()
	s.failWaiters(&s.restartWaiters, ErrOperationSuperseded)
	s.failWaiters(&s.startWaiters, ErrOperationSuperseded)

	if s.handle == nil {
		s.phase = PhaseStopped
		s.nextRestart = time.Time{}
		s.lastError = ""
		s.updatedAt = time.Now()
		s.publish()
		reply <- nil
		return
	}
	s.stopWaiters = append(s.stopWaiters, reply)
	s.beginTerminate()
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
		reply <- s.beginStart()
		return
	}
	s.manualRestart = true
	s.autoRestart = false
	s.restartWaiters = append(s.restartWaiters, reply)
	s.beginTerminate()
}

func (s *ProcessSupervisor) beginStart() error {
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
			"initialDelay", s.spec.Health.InitialDelay)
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
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		defer cancel()
		err := s.runner.Terminate(ctx, s.spec, handle)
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
	s.autoRestart = false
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
	s.autoRestart = false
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
	expected := s.phase == PhaseStopping || s.phase == PhaseStopFailed
	exitedPID := s.handle.PID
	s.cancelHealth()
	s.cancelStableTimer()
	s.cancelTerminate()
	if s.registry != nil {
		s.registry.Remove(s.spec.Name)
	}
	s.handle = nil
	s.terminateRun = false
	s.lastExit = &ExitInfo{Code: event.exit.Code, At: time.Now(), Expected: expected}
	s.startedAt = time.Time{}
	s.healthFails = 0
	if s.spec.Health.Type == config.HealthDisabled {
		s.health = HealthDisabled
	} else {
		s.health = HealthUnknown
	}
	s.completeWaiters(&s.stopWaiters, nil)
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
		s.phase = PhaseStopped
		s.lastError = ""
		s.nextRestart = time.Time{}
		s.failWaiters(&s.restartWaiters, ErrOperationSuperseded)
		s.failWaiters(&s.startWaiters, ErrOperationSuperseded)
		s.updatedAt = time.Now()
		s.publish()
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
	if s.autoRestart {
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
	s.healthFails++
	s.health = HealthUnknown
	s.lastError = event.err.Error()
	if s.healthFails < s.spec.Health.FailureThreshold {
		if s.phase == PhaseStarting {
			slog.Info("进程尚未就绪，将继续健康检查", "name", s.spec.Name, "pid", s.handle.PID, "attempt", s.healthFails, "threshold", s.spec.Health.FailureThreshold, "err", event.err)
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
