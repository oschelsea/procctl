package process

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"sync"

	"procctl/config"
)

// ReloadAction 配置重载对单个进程的处理方式。
type ReloadAction string

const (
	// ReloadUnchanged 配置没有变化，进程不受影响。
	ReloadUnchanged ReloadAction = "unchanged"
	// ReloadAdded 新配置中新增的进程。
	ReloadAdded ReloadAction = "added"
	// ReloadChanged 配置有变化：旧实例已停止，之后按新配置管理。
	ReloadChanged ReloadAction = "changed"
	// ReloadRemoved 新配置中已删除：实例已停止，不再受管。
	ReloadRemoved ReloadAction = "removed"
)

// ReloadResult 配置重载中单个进程的处理结果。
type ReloadResult struct {
	Name   string
	Action ReloadAction
	// Started 本次重载是否把该进程启动了起来：新增并自动启动、变更后按新配置启动，
	// 或作为它们的依赖被拉起（此时 Action 为 ReloadUnchanged）。
	Started bool
	Err     error
}

// Reload 把运行中的进程集合切换到新配置，只动有变化的进程：
//
//   - 未变更：不受影响，实例保持运行。
//   - 已删除：停止实例并移出管理；上一实例残留的进程也一并终止。
//   - 有变更：停止旧实例；重载前处于"应运行"状态的按新配置重新启动，原本就停着的保持停止，
//     除非这次把它从禁用改为启用，或把 autoStart 从 false 改为 true。新配置中被禁用的不会启动。
//   - 新增：enabled 且 autoStart 的立即启动。
//
// 停止按旧依赖图的逆序进行，启动按新依赖图的顺序进行并等待就绪；需要启动的进程所依赖的进程
// 若没有在运行，会像 StartProcess 一样被一并拉起。依赖某个变更进程的其他进程不会被连带重启。
//
// 新配置整体校验不通过，或会用版本占位符没有解析成功的配置替换正在运行的实例时，返回错误，不做任何变更。
// 停止旧实例期间控制器开始关闭时同样返回错误：新配置不生效，尚未停完的实例交给关闭流程接着停止。
// 除此之外配置一定会生效：
// 之后的失败（旧实例停不掉、新实例未就绪等）体现在各进程的结果里。
func (c *Controller) Reload(ctx context.Context, specs []config.ProcessSpec) ([]ReloadResult, error) {
	if len(specs) == 0 {
		return nil, fmt.Errorf("进程配置列表不能为空")
	}
	owned := make([]config.ProcessSpec, len(specs))
	for i, spec := range specs {
		owned[i] = spec.Clone()
	}
	if err := config.ValidateSpecs(owned); err != nil {
		return nil, err
	}
	topo, err := topologicalOrder(owned)
	if err != nil {
		return nil, err
	}
	next := make(map[string]config.ProcessSpec, len(owned))
	for _, spec := range owned {
		next[spec.Name] = spec
	}

	if err := c.acquireOp(ctx); err != nil {
		return nil, err
	}
	defer c.releaseOp()
	if c.ensureAcceptingStarts() != nil {
		return nil, fmt.Errorf("控制器正在关闭，拒绝重载配置")
	}
	// 轮到本次重载时，调用方的预算可能刚好用完。
	// 此时还没有动任何进程，直接放弃比带着过期的预算停一半要好。
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("等待其他操作完成时已超时: %w", err)
	}

	actions := make(map[string]ReloadAction, len(next)+len(c.specs))
	wasUp := make(map[string]bool, len(c.specs))
	hadInstance := make(map[string]bool, len(c.specs))
	retiring := map[string]bool{}
	for name, old := range c.specs {
		snapshot := c.supervisors[name].Snapshot()
		wasUp[name] = snapshot.DesiredState == DesiredUp
		hadInstance[name] = snapshot.PID > 0
		updated, kept := next[name]
		switch {
		case !kept:
			actions[name] = ReloadRemoved
			retiring[name] = true
		case old.Equal(updated):
			actions[name] = ReloadUnchanged
		default:
			actions[name] = ReloadChanged
			retiring[name] = true
		}
	}
	targets := map[string]bool{}
	for name, spec := range next {
		old, existed := c.specs[name]
		if !existed {
			actions[name] = ReloadAdded
		}
		if !spec.Enabled {
			continue
		}
		switch actions[name] {
		case ReloadAdded:
			targets[name] = spec.AutoStart
		case ReloadChanged:
			newlyAutoStarted := spec.AutoStart && (!old.Enabled || !old.AutoStart)
			targets[name] = wasUp[name] || newlyAutoStarted
		}
	}
	// 版本占位符找不到匹配的文件（例如旧版本已删、新版本尚未放好）时，新实例多半起不来。
	// 不能为它停掉正在运行的旧实例；拒绝整个重载，与配置校验不通过一样不做任何变更。
	for _, name := range slices.Sorted(maps.Keys(targets)) {
		if !targets[name] || !hadInstance[name] {
			continue
		}
		if text := next[name].NewlyUnresolvedVersion(c.specs[name]); text != "" {
			return nil, fmt.Errorf("进程 %s 的配置 %q 没有找到匹配的版本，拒绝用它替换正在运行的实例", name, text)
		}
	}
	slog.Info("开始重载配置",
		"added", namesWithAction(actions, ReloadAdded),
		"changed", namesWithAction(actions, ReloadChanged),
		"removed", namesWithAction(actions, ReloadRemoved),
		"unchanged", len(namesWithAction(actions, ReloadUnchanged)))

	removed := make(map[string]bool, len(retiring))
	for name := range retiring {
		removed[name] = actions[name] == ReloadRemoved
	}
	// 停止旧实例只受预算约束，不随调用方取消：procctl stop 会取消进行中的 RPC 请求，
	// 若取消传到这里，正在优雅退出的旧实例会被当作"停不下来"而立即强制终止。
	// 控制器开始关闭则立即让位：关闭流程要停止全部进程，不能让其余进程等在后面、耗尽关闭预算。
	detached, cancelDetached := withoutCancel(ctx)
	retireCtx, retireDone := c.operationContext(detached)
	retired, inherited, retireErrs := c.retireLocked(retireCtx, retiring, removed)
	retireDone()
	cancelDetached()
	if len(retired) < len(retiring) {
		c.restoreRetiredLocked(retired, inherited)
		slog.Warn("控制器正在关闭，配置重载已中止，新配置未生效")
		return nil, fmt.Errorf("重载已中止，新配置未生效: %w", errShuttingDown)
	}

	created := make(map[string]*ProcessSupervisor, len(next))
	for name, action := range actions {
		if action != ReloadAdded && action != ReloadChanged {
			continue
		}
		supervisor := c.newSupervisor(next[name])
		// 变更的进程若还留着上一实例的残留进程，交给新的 supervisor，下次启动前照常终止。
		supervisor.adoptLeftovers(inherited[name])
		created[name] = supervisor
	}
	// Snapshots/Snapshot 不经过操作门，只在这里与集合的替换互斥。
	c.mu.Lock()
	for name, action := range actions {
		switch action {
		case ReloadRemoved:
			delete(c.specs, name)
			delete(c.supervisors, name)
		case ReloadAdded, ReloadChanged:
			c.specs[name] = next[name]
			c.supervisors[name] = created[name]
			if c.shuttingDown {
				created[name].refuseStarts()
			}
		}
	}
	c.topo = topo
	c.mu.Unlock()

	// 旧实例无法确认已退出的进程不能再启动新实例：两个实例会争抢端口和文件，
	// 新实例的 PID 记录还会覆盖旧实例的，使旧实例彻底失去跟踪。
	blocked := map[string]error{}
	for name, retireErr := range retireErrs {
		if _, kept := next[name]; kept {
			blocked[name] = fmt.Errorf("旧实例未能确认退出，新配置已生效但未启动: %w", retireErr)
		}
	}
	selected := map[string]bool{}
	for name, wanted := range targets {
		if _, isBlocked := blocked[name]; wanted && !isBlocked {
			c.addDependencyClosure(name, selected)
		}
	}
	startOK := map[string]bool{}
	startErrs := map[string]error{}
	if len(selected) > 0 {
		startCtx, done := c.operationContext(ctx)
		defer done()
		if abortErr := reloadStartAborted(startCtx); abortErr != nil {
			// 停止阶段结束时已不能再启动：不带着已取消的上下文去启动，结果里说清楚原因。
			for name := range selected {
				_, isBlocked := blocked[name]
				// 作为依赖被选中的未变更进程本来就在运行，不受影响。
				if running := actions[name] == ReloadUnchanged && hadInstance[name]; !isBlocked && !running {
					startErrs[name] = abortErr
				}
			}
		} else {
			for _, result := range c.startSelectedLocked(startCtx, selected, blocked) {
				if result.Err != nil {
					startErrs[result.Name] = result.Err
				} else {
					startOK[result.Name] = true
				}
			}
		}
	}

	results := make([]ReloadResult, 0, len(actions))
	failed := 0
	for name, action := range actions {
		result := ReloadResult{Name: name, Action: action}
		switch {
		case blocked[name] != nil:
			result.Err = blocked[name]
		case retireErrs[name] != nil:
			result.Err = fmt.Errorf("已移出管理，但未能确认其实例已退出: %w", retireErrs[name])
		case startErrs[name] != nil:
			result.Err = startErrs[name]
		case startOK[name]:
			// 作为依赖被选中、但本来就在运行的未变更进程不算"被启动"。
			result.Started = action != ReloadUnchanged || !hadInstance[name]
		}
		if result.Err != nil {
			failed++
			slog.Error("重载配置时处理进程失败", "name", name, "action", action, "err", result.Err)
		}
		results = append(results, result)
	}
	sort.Slice(results, func(i, j int) bool { return results[i].Name < results[j].Name })
	slog.Info("配置重载完成", "processes", len(next), "failed", failed)
	return results, nil
}

// withoutCancel 返回不随 ctx 取消、但保留其截止时间的上下文。
func withoutCancel(ctx context.Context) (context.Context, context.CancelFunc) {
	detached := context.WithoutCancel(ctx)
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(detached, deadline)
	}
	return context.WithCancel(detached)
}

// reloadStartAborted 返回重载不能进入启动阶段的原因；可以启动时返回 nil。
func reloadStartAborted(ctx context.Context) error {
	switch cause := context.Cause(ctx); {
	case cause == nil:
		return nil
	case errors.Is(cause, context.DeadlineExceeded):
		return fmt.Errorf("重载预算已用尽，进程未启动（可用 start 单独启动）: %w", cause)
	default:
		return fmt.Errorf("重载已中止，进程未启动: %w", cause)
	}
}

// retireLocked 让 retiring 中的进程退役（停止实例并关闭 supervisor），按当前依赖图的逆序分层并行。
// sweepLeftovers 标出哪些进程要连同上一实例残留的进程一起终止；其余进程的残留进程在返回值中交出。
// 另返回无法确认实例已退出的进程及原因。调用方须占用操作门。
//
// ctx 来自 operationContext；控制器开始关闭时不再等待，retired 只包含已经退役的进程，其余的 supervisor 仍可使用。
func (c *Controller) retireLocked(ctx context.Context, retiring, sweepLeftovers map[string]bool) (retired map[string]bool, inherited map[string]*leftoverTree, errs map[string]error) {
	retired = map[string]bool{}
	inherited = map[string]*leftoverTree{}
	errs = map[string]error{}
	var resultMu sync.Mutex
	levels := c.levels(retiring)
	for levelIndex := len(levels) - 1; levelIndex >= 0 && !interruptedByShutdown(ctx); levelIndex-- {
		var wg sync.WaitGroup
		for _, name := range levels[levelIndex] {
			wg.Add(1)
			go func(processName string) {
				defer wg.Done()
				tree, err := c.supervisors[processName].Retire(ctx, sweepLeftovers[processName])
				if errors.Is(err, errShuttingDown) {
					return
				}
				resultMu.Lock()
				defer resultMu.Unlock()
				retired[processName] = true
				if tree != nil {
					inherited[processName] = tree
				}
				if err != nil {
					errs[processName] = err
				}
			}(name)
		}
		wg.Wait()
	}
	return retired, inherited, errs
}

// restoreRetiredLocked 在重载中止后为已经退役的进程按原配置重建 supervisor，使进程集合与依赖图保持原样，
// 供随后的关闭流程使用。这些进程的实例已经停止，不会再启动。
func (c *Controller) restoreRetiredLocked(retired map[string]bool, inherited map[string]*leftoverTree) {
	restored := make(map[string]*ProcessSupervisor, len(retired))
	for name := range retired {
		supervisor := c.newSupervisor(c.specs[name])
		supervisor.refuseStarts()
		supervisor.adoptLeftovers(inherited[name])
		restored[name] = supervisor
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.Copy(c.supervisors, restored)
}

func namesWithAction(actions map[string]ReloadAction, wanted ReloadAction) []string {
	names := []string{}
	for name, action := range actions {
		if action == wanted {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
