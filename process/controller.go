package process

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"procctl/config"
)

// waitReadyBackoffGrace 依赖进程持续退避重试（BACKOFF）时，waitReady 允许等待的上限；
// 超过该时长仍无法进入 RUNNING 即视为启动失败，避免无限重试配置导致编排无限挂起。
const waitReadyBackoffGrace = 3 * time.Minute

// errShuttingDown 是关闭流程开始后拒绝或中止启动的原因。
var errShuttingDown = errors.New("控制器正在关闭，拒绝启动新进程")

// errStopHandedOver 是关闭流程开始后停止操作提前返回的原因：已发出的停止没有中断，由关闭流程接着完成。
var errStopHandedOver = errors.New("控制器正在关闭，由关闭流程继续停止")

// Controller 负责编排依赖关系和全局生命周期；单进程状态由 ProcessSupervisor 独占。
type Controller struct {
	// opGate 是容量为 1 的操作门：启停、重载等操作逐个执行，写入即占用，读出即释放。
	// 不用互斥锁，是因为排队等待必须能随调用方的 ctx 结束（见 acquireOp）。
	opGate chan struct{}
	mu     sync.RWMutex

	specs        map[string]config.ProcessSpec
	supervisors  map[string]*ProcessSupervisor
	topo         []string
	shuttingDown bool
	// opsCtx 在关闭流程开始时取消，占用操作门的操作的等待都受它约束（见 operationContext）。
	opsCtx    context.Context
	cancelOps context.CancelCauseFunc
	// registry 与 newSupervisor 供配置重载时为新增或变更的进程创建 supervisor。
	registry      *PidRegistry
	newSupervisor func(config.ProcessSpec) *ProcessSupervisor

	// waitReadyBackoff 是 waitReady 对 BACKOFF 状态的等待上限，默认 waitReadyBackoffGrace。
	// 独立字段便于测试调整。
	waitReadyBackoff time.Duration
}

func NewController(specs []config.ProcessSpec, registry *PidRegistry) (*Controller, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("进程配置列表不能为空")
	}
	ownedSpecs := make([]config.ProcessSpec, len(specs))
	for i, spec := range specs {
		ownedSpecs[i] = spec.Clone()
	}
	if err := config.ValidateSpecs(ownedSpecs); err != nil {
		return nil, err
	}
	topo, err := topologicalOrder(ownedSpecs)
	if err != nil {
		return nil, err
	}
	opsCtx, cancelOps := context.WithCancelCause(context.Background())
	c := &Controller{
		opGate:           make(chan struct{}, 1),
		opsCtx:           opsCtx,
		cancelOps:        cancelOps,
		specs:            make(map[string]config.ProcessSpec, len(specs)),
		supervisors:      make(map[string]*ProcessSupervisor, len(specs)),
		topo:             topo,
		registry:         registry,
		waitReadyBackoff: waitReadyBackoffGrace,
	}
	c.newSupervisor = func(spec config.ProcessSpec) *ProcessSupervisor {
		return NewProcessSupervisor(spec, nil, nil, c.registry)
	}
	for _, spec := range ownedSpecs {
		c.specs[spec.Name] = spec
		c.supervisors[spec.Name] = c.newSupervisor(spec)
	}
	return c, nil
}

// acquireOp 占用操作门。门被其他操作占用时最多等到 ctx 结束，此时返回错误且没有占用；
// 门空闲时即使 ctx 已结束也会占用成功，由调用方按各自的方式处理过期的预算。
func (c *Controller) acquireOp(ctx context.Context) error {
	select {
	case c.opGate <- struct{}{}:
		return nil
	default:
	}
	select {
	case c.opGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("等待其他操作完成时已超时: %w", ctx.Err())
	}
}

func (c *Controller) releaseOp() { <-c.opGate }

// operationContext 返回占用操作门的操作使用的上下文：继承 ctx，并在关闭流程开始时立即取消。
//
// 启动要等依赖就绪，停止要等实例优雅退出，都可能长达数分钟，期间一直占用操作门。关闭必须能打断这些等待：
// 否则关闭流程排队等门时预算就已耗尽，轮到它时其余受管进程只能直接强制终止。
// 被打断的只是等待：已经发给 supervisor 的停止照常进行，关闭流程随后接着等它完成。
func (c *Controller) operationContext(ctx context.Context) (context.Context, func()) {
	opCtx, cancel := context.WithCancelCause(ctx)
	// 关闭已经开始的必须在返回之前取消：AfterFunc 在另一个协程中执行，来不及拦住紧接着发出的停止请求。
	if c.opsCtx.Err() != nil {
		cancel(context.Cause(c.opsCtx))
	}
	detach := context.AfterFunc(c.opsCtx, func() { cancel(context.Cause(c.opsCtx)) })
	return opCtx, func() {
		detach()
		cancel(nil)
	}
}

// interruptedByShutdown 判断 operationContext 返回的上下文是否因关闭流程开始而取消。
func interruptedByShutdown(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errShuttingDown)
}

func (c *Controller) StartProcess(ctx context.Context, name string) error {
	if err := c.acquireOp(ctx); err != nil {
		return err
	}
	defer c.releaseOp()
	if err := c.ensureAcceptingStarts(); err != nil {
		return err
	}
	ctx, done := c.operationContext(ctx)
	defer done()
	if _, ok := c.specs[name]; !ok {
		return fmt.Errorf("进程不存在: %s", name)
	}
	closure := map[string]bool{}
	c.addDependencyClosure(name, closure)

	if len(c.specs[name].Dependencies) > 0 {
		if err := c.supervisors[name].waitForDependencies(ctx); err != nil {
			c.notifyDependencyFailed(name, err)
			return err
		}
	}
	for _, current := range c.topo {
		if !closure[current] {
			continue
		}
		// 关闭流程可能在此窗口开始（RPC 请求不随 shutdown 取消），
		// 每启动一个进程前重新检查启动闸门，避免关闭期间拉起新进程。
		if err := c.ensureAcceptingStarts(); err != nil {
			c.notifyDependencyFailed(name, err)
			return err
		}
		spec := c.specs[current]
		if !spec.Enabled {
			err := fmt.Errorf("依赖或目标进程 %s 已禁用", current)
			c.notifyDependencyFailed(name, err)
			return err
		}
		if err := c.startSupervisor(ctx, current, current != name); err != nil {
			wrapped := fmt.Errorf("启动进程 %s: %w", current, err)
			c.notifyDependencyFailed(name, wrapped)
			return wrapped
		}
	}
	return nil
}

func (c *Controller) StopProcess(ctx context.Context, name string) error {
	if err := c.acquireOp(ctx); err != nil {
		return err
	}
	defer c.releaseOp()
	supervisor, ok := c.supervisors[name]
	if !ok {
		return fmt.Errorf("进程不存在: %s", name)
	}
	ctx, done := c.operationContext(ctx)
	defer done()
	err := supervisor.Stop(ctx)
	if err != nil && interruptedByShutdown(ctx) {
		return errStopHandedOver
	}
	return err
}

func (c *Controller) RestartProcess(ctx context.Context, name string) error {
	if err := c.acquireOp(ctx); err != nil {
		return err
	}
	defer c.releaseOp()
	if err := c.ensureAcceptingStarts(); err != nil {
		return err
	}
	ctx, done := c.operationContext(ctx)
	defer done()
	spec, ok := c.specs[name]
	if !ok {
		return fmt.Errorf("进程不存在: %s", name)
	}
	if !spec.Enabled {
		return fmt.Errorf("进程 %s 已禁用", name)
	}

	visited := make(map[string]bool, len(c.specs))
	for _, dependency := range spec.Dependencies {
		if err := c.startDependencyTree(ctx, dependency, visited); err != nil {
			return err
		}
	}
	// 拉起依赖期间关闭流程可能已经开始，此时不能再动目标进程。
	if err := c.ensureAcceptingStarts(); err != nil {
		return err
	}
	return c.describeStartFailure(ctx, name, c.supervisors[name].Restart(ctx))
}

// describeStartFailure 为启动目标进程的错误补充说明：命令没能启动、但已按重启策略安排重试时，
// 操作仍按失败返回（进程并没有起来），同时让调用方知道稍后会自动重试。
func (c *Controller) describeStartFailure(ctx context.Context, name string, err error) error {
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil && c.supervisors[name].Snapshot().Phase == PhaseBackoff {
		return fmt.Errorf("启动失败，已按重启策略安排自动重试: %w", err)
	}
	return err
}

func (c *Controller) StartAll(ctx context.Context) []ProcessOperationResult {
	if err := c.acquireOp(ctx); err != nil {
		return []ProcessOperationResult{{Name: "*", Err: err}}
	}
	defer c.releaseOp()
	if err := c.ensureAcceptingStarts(); err != nil {
		return []ProcessOperationResult{{Name: "*", Err: err}}
	}
	ctx, done := c.operationContext(ctx)
	defer done()
	selected := map[string]bool{}
	for name, spec := range c.specs {
		if spec.Enabled && spec.AutoStart {
			c.addDependencyClosure(name, selected)
		}
	}
	return c.startSelectedLocked(ctx, selected, nil)
}

// startSelectedLocked 按依赖层启动 selected 中的进程并等待就绪，同层并行；调用方须占用操作门。
// selected 必须对依赖封闭。blocked 中的进程不会被启动，直接以对应错误作为结果，依赖它们的进程随之失败。
func (c *Controller) startSelectedLocked(ctx context.Context, selected map[string]bool, blocked map[string]error) []ProcessOperationResult {
	for name := range selected {
		if _, isBlocked := blocked[name]; isBlocked {
			continue
		}
		if len(c.specs[name].Dependencies) > 0 {
			if err := c.supervisors[name].waitForDependencies(ctx); err != nil {
				slog.Warn("设置依赖等待状态失败", "name", name, "err", err)
			}
		}
	}
	levels := c.levels(selected)
	results := make([]ProcessOperationResult, 0, len(selected))
	failed := make(map[string]error, len(selected))
	for _, level := range levels {
		levelResults := make([]ProcessOperationResult, len(level))
		var wg sync.WaitGroup
		for i, name := range level {
			if err, isBlocked := blocked[name]; isBlocked {
				levelResults[i] = ProcessOperationResult{Name: name, Err: err}
				continue
			}
			if err := c.dependencyFailure(name, failed); err != nil {
				levelResults[i] = ProcessOperationResult{Name: name, Err: err}
				c.notifyDependencyFailed(name, err)
				continue
			}
			wg.Add(1)
			go func(index int, processName string) {
				defer wg.Done()
				err := c.startSelected(ctx, processName)
				levelResults[index] = ProcessOperationResult{Name: processName, Err: err}
				if err != nil {
					// 启动请求可能没有送达（预算已用完、关闭流程开始）。此后编排不会再处理该进程，
					// 必须让它离开 WAITING_DEPENDENCY；已经开始启动的进程不受这个通知影响。
					c.notifyDependencyFailed(processName, err)
				}
			}(i, name)
		}
		wg.Wait()
		results = append(results, levelResults...)
		for _, result := range levelResults {
			if result.Err != nil {
				failed[result.Name] = result.Err
			}
		}
	}
	return results
}

// startSelected 启动编排中的一个进程并等待就绪，其依赖均已就绪。
func (c *Controller) startSelected(ctx context.Context, name string) error {
	// 关闭流程开始后拒绝继续拉起进程
	if err := c.ensureAcceptingStarts(); err != nil {
		return err
	}
	if !c.specs[name].Enabled {
		return fmt.Errorf("进程已禁用")
	}
	// 预算可能已被前面的层用完，或编排已被取消：不再拉起一个无法等到它就绪的进程。
	if ctx.Err() != nil {
		return fmt.Errorf("启动编排已中止，进程未启动: %w", context.Cause(ctx))
	}
	if err := c.startSupervisor(ctx, name, true); err != nil {
		return fmt.Errorf("等待就绪: %w", err)
	}
	return nil
}

func (c *Controller) dependencyFailure(name string, failed map[string]error) error {
	for _, dependency := range c.specs[name].Dependencies {
		if err, ok := failed[dependency]; ok {
			return fmt.Errorf("依赖 %s 未就绪: %w", dependency, err)
		}
	}
	return nil
}

func (c *Controller) StopAll(ctx context.Context) []ProcessOperationResult {
	if err := c.acquireOp(ctx); err != nil {
		return []ProcessOperationResult{{Name: "*", Err: err}}
	}
	defer c.releaseOp()
	ctx, done := c.operationContext(ctx)
	defer done()
	results := c.stopAllLocked(ctx)
	if interruptedByShutdown(ctx) {
		for i := range results {
			results[i].Err = errStopHandedOver
		}
	}
	return results
}

// Reserve 占住操作门并返回释放函数（可重复调用），期间所有启停、重载以及 Shutdown 都排队等待。
// 供控制器在开始接收外部命令之前预留：清理上次遗留的实例必须先于任何启动，否则新实例会与旧实例同时运行。
func (c *Controller) Reserve() (release func()) {
	c.opGate <- struct{}{}
	return sync.OnceFunc(c.releaseOp)
}

// Shutdown 停止全部进程并关闭各 supervisor。ctx 限定的是停止流程的预算：
// 等待进行中的操作结束不受它限制，否则会带着仍在运行的受管进程直接退出。
func (c *Controller) Shutdown(ctx context.Context) []ProcessOperationResult {
	// 先打断进行中的操作再排队，见 operationContext。
	c.BeginShutdown()
	c.opGate <- struct{}{}
	defer c.releaseOp()
	results := c.stopAllLocked(ctx)
	// Close 阶段同样按依赖层并行，避免多进程串行关闭（每进程最多约 40s）耗尽总预算
	all := make(map[string]bool, len(c.specs))
	for name := range c.specs {
		all[name] = true
	}
	levels := c.levels(all)
	for levelIndex := len(levels) - 1; levelIndex >= 0; levelIndex-- {
		level := levels[levelIndex]
		levelResults := make([]ProcessOperationResult, len(level))
		var wg sync.WaitGroup
		for i, name := range level {
			wg.Add(1)
			go func(index int, processName string) {
				defer wg.Done()
				if err := c.supervisors[processName].Close(ctx); err != nil {
					levelResults[index] = ProcessOperationResult{Name: processName, Err: fmt.Errorf("关闭 supervisor: %w", err)}
				}
			}(i, name)
		}
		wg.Wait()
		for _, res := range levelResults {
			if res.Err != nil {
				results = append(results, res)
			}
		}
	}
	return results
}

// BeginShutdown 关闭启动闸门并打断进行中的操作；可在耗时的停止流程开始前调用，可重复调用。
// 各 supervisor 从此也不再自行重启进程，但还不停止正在运行的实例。
func (c *Controller) BeginShutdown() {
	c.mu.Lock()
	c.shuttingDown = true
	for _, supervisor := range c.supervisors {
		supervisor.refuseStarts()
	}
	c.mu.Unlock()
	c.cancelOps(errShuttingDown)
}

// IsShuttingDown 返回控制器是否已进入关闭流程（BeginShutdown 已调用）。
// RPC 入口可据此快速拒绝 start/restart，避免关闭期间拉起新进程。
func (c *Controller) IsShuttingDown() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.shuttingDown
}

func (c *Controller) Snapshots() []ProcessSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	result := make([]ProcessSnapshot, 0, len(c.supervisors))
	for _, supervisor := range c.supervisors {
		result = append(result, supervisor.Snapshot())
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result
}

func (c *Controller) Snapshot(name string) (ProcessSnapshot, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	supervisor, ok := c.supervisors[name]
	if !ok {
		return ProcessSnapshot{}, false
	}
	return supervisor.Snapshot(), true
}

// stopAllLocked 按依赖逆序逐层停止全部进程，返回没能停止的进程。调用方须占用操作门。
// ctx 结束后不再向后面的层发停止请求：上一层可能还没有停完，它们依赖的进程不能先被停掉。
func (c *Controller) stopAllLocked(ctx context.Context) []ProcessOperationResult {
	results := make([]ProcessOperationResult, 0, len(c.topo))
	selected := make(map[string]bool, len(c.specs))
	for name := range c.specs {
		selected[name] = true
	}
	levels := c.levels(selected)
	for levelIndex := len(levels) - 1; levelIndex >= 0; levelIndex-- {
		level := levels[levelIndex]
		if ctx.Err() != nil {
			for _, name := range level {
				if c.needsStop(name) {
					results = append(results, ProcessOperationResult{Name: name, Err: fmt.Errorf("尚未停止: %w", context.Cause(ctx))})
				}
			}
			continue
		}
		levelResults := make([]ProcessOperationResult, len(level))
		var wg sync.WaitGroup
		for i, name := range level {
			wg.Add(1)
			go func(index int, processName string) {
				defer wg.Done()
				levelResults[index] = ProcessOperationResult{Name: processName, Err: c.supervisors[processName].Stop(ctx)}
			}(i, name)
		}
		wg.Wait()
		for _, res := range levelResults {
			if res.Err != nil {
				results = append(results, res)
			}
		}
	}
	return results
}

// needsStop 判断进程是否还有需要停止的东西。没有实例在运行不等于已经停下：
// 退避中的进程到时间会自行重启，主进程已退出的可能还留着它启动的服务。
func (c *Controller) needsStop(name string) bool {
	snapshot := c.supervisors[name].Snapshot()
	switch snapshot.Phase {
	case PhaseStarting, PhaseBackoff, PhaseStopping:
		return true
	}
	if snapshot.PID > 0 {
		return true
	}
	record, ok := c.registry.Get(name)
	return ok && len(record.alivePids()) > 0
}

func (c *Controller) startDependencyTree(ctx context.Context, name string, visited map[string]bool) error {
	if visited[name] {
		return nil
	}
	visited[name] = true
	// 关闭流程开始后拒绝继续拉起依赖
	if err := c.ensureAcceptingStarts(); err != nil {
		return err
	}
	spec, ok := c.specs[name]
	if !ok {
		return fmt.Errorf("依赖进程不存在: %s", name)
	}
	if !spec.Enabled {
		return fmt.Errorf("依赖进程 %s 已禁用", name)
	}
	for _, dependency := range spec.Dependencies {
		if err := c.startDependencyTree(ctx, dependency, visited); err != nil {
			return err
		}
	}
	if err := c.startSupervisor(ctx, name, true); err != nil {
		return fmt.Errorf("启动依赖 %s: %w", name, err)
	}
	return nil
}

// startSupervisor 启动进程。waitReady 为 true 时等待它就绪：初次启动失败但已进入 BACKOFF 的，
// 继续等待重试结果，避免将可自动恢复的启动错误误判为最终失败。
// waitReady 为 false 时不等待重试，命令没能启动就返回错误。
func (c *Controller) startSupervisor(ctx context.Context, name string, waitReady bool) error {
	supervisor := c.supervisors[name]
	err := supervisor.Start(ctx)
	if !waitReady {
		return c.describeStartFailure(ctx, name, err)
	}
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil && supervisor.Snapshot().Phase != PhaseBackoff {
		return err
	}
	// 没有健康检查的进程启动成功即就绪。不再查询状态：一次性任务此时可能已经正常结束，
	// 查到 STOPPED 会被误判为启动失败，连带依赖它的进程都不启动。
	if err == nil && c.specs[name].Health.Type == config.HealthDisabled {
		return nil
	}
	return c.waitReady(ctx, name)
}

func (c *Controller) waitReady(ctx context.Context, name string) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	began := time.Now()
	oneShot := c.specs[name].Health.Type == config.HealthDisabled
	var backoffSince time.Time
	for {
		snapshot, ok := c.Snapshot(name)
		if !ok {
			return fmt.Errorf("进程不存在")
		}
		if snapshot.Ready() {
			return nil
		}
		// 退避重试后启动成功的一次性任务，可能在两次查询之间就已正常结束：它启动过，同样算就绪。
		if exit := snapshot.LastExit; oneShot && snapshot.Phase == PhaseStopped &&
			exit != nil && exit.Code == 0 && !exit.Expected && exit.At.After(began) {
			return nil
		}
		if snapshot.Phase == PhaseFailed || snapshot.Phase == PhaseStopFailed || snapshot.DesiredState == DesiredDown {
			if snapshot.LastError != "" {
				return fmt.Errorf("%s", snapshot.LastError)
			}
			return fmt.Errorf("进程状态为 %s", snapshot.Phase)
		}
		// never 策略下健康检查达到失败阈值后进程不会被重启，而是保持 RUNNING/UNHEALTHY 并继续探测。
		// 该状态没有自动收敛路径，继续等待会让启动编排及其持有的操作门无限挂起。
		// 其他策略在重启前也会短暂处于该状态，随后进入 STOPPING/BACKOFF，由下方的退避上限收敛。
		if snapshot.Phase == PhaseRunning && snapshot.Health == HealthUnhealthy && c.specs[name].Restart.Policy == config.RestartNever {
			if snapshot.LastError != "" {
				return fmt.Errorf("进程 %s 健康检查连续失败（重启策略为 never，不会自动重启）: %s", name, snapshot.LastError)
			}
			return fmt.Errorf("进程 %s 健康检查连续失败（重启策略为 never，不会自动重启）", name)
		}
		// BACKOFF 表示进程崩溃后正在退避重试：无限重试（maxAttempts=-1）时
		// 永不进入 FAILED，若不作限制会使依赖方与整个编排无限等待。
		// 首次进入 BACKOFF 后即开始累计等待时长（不因短暂切回 STARTING 重置），
		// 持续无法就绪超过上限即返回错误让编排收敛。
		if snapshot.Phase == PhaseBackoff && backoffSince.IsZero() {
			backoffSince = time.Now()
		}
		if !backoffSince.IsZero() && time.Since(backoffSince) > c.waitReadyBackoff {
			return fmt.Errorf("进程 %s 持续退避超过 %s，视为启动失败", name, c.waitReadyBackoff)
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ticker.C:
		}
	}
}

func (c *Controller) ensureAcceptingStarts() error {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.shuttingDown {
		return errShuttingDown
	}
	return nil
}

// notifyDependencyFailed 将依赖启动失败通知目标进程，使其从 WAITING_DEPENDENCY 进入 FAILED。
// 使用独立超时上下文，避免调用方 ctx 已取消时通知丢失导致状态悬挂。
func (c *Controller) notifyDependencyFailed(name string, err error) {
	notifyCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.supervisors[name].dependencyFailed(notifyCtx, err)
}

func (c *Controller) addDependencyClosure(name string, selected map[string]bool) {
	if selected[name] {
		return
	}
	selected[name] = true
	for _, dependency := range c.specs[name].Dependencies {
		c.addDependencyClosure(dependency, selected)
	}
}

func (c *Controller) levels(selected map[string]bool) [][]string {
	remaining := make(map[string]int, len(selected))
	dependents := make(map[string][]string, len(selected))
	for name := range selected {
		remaining[name] = 0
		for _, dependency := range c.specs[name].Dependencies {
			if selected[dependency] {
				remaining[name]++
				dependents[dependency] = append(dependents[dependency], name)
			}
		}
	}
	var levels [][]string
	for len(remaining) > 0 {
		var level []string
		for name, count := range remaining {
			if count == 0 {
				level = append(level, name)
			}
		}
		sort.Slice(level, func(i, j int) bool {
			left, right := c.specs[level[i]], c.specs[level[j]]
			if left.Priority != right.Priority {
				return left.Priority < right.Priority
			}
			return level[i] < level[j]
		})
		if len(level) == 0 {
			break
		}
		levels = append(levels, level)
		for _, name := range level {
			delete(remaining, name)
			for _, dependent := range dependents[name] {
				remaining[dependent]--
			}
		}
	}
	return levels
}

func topologicalOrder(specs []config.ProcessSpec) ([]string, error) {
	selected := make(map[string]bool, len(specs))
	c := &Controller{specs: make(map[string]config.ProcessSpec, len(specs))}
	for _, spec := range specs {
		c.specs[spec.Name] = spec
		selected[spec.Name] = true
	}
	levels := c.levels(selected)
	var result []string
	for _, level := range levels {
		result = append(result, level...)
	}
	if len(result) != len(specs) {
		return nil, fmt.Errorf("依赖图包含循环")
	}
	return result, nil
}
