package process

import (
	"context"
	"runtime"
	"slices"
	"sync"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/model"
)

const (
	// treePollInterval 等待进程树退出时的轮询间隔。
	treePollInterval = 100 * time.Millisecond
	// defaultTreeKillGrace 没有配置来源时（关闭兜底强杀等）发出优雅终止信号后的等待时长。
	defaultTreeKillGrace = 2 * time.Second
	// postCommandSignalGrace shutdown.command 已用完 shutdown.timeout 后，
	// 发送终止信号到强制终止之间保留的固定宽限。
	postCommandSignalGrace = 2 * time.Second
	// leftoverTreeGrace 主进程已退出后，进程树中残留子进程的收尾窗口。
	leftoverTreeGrace = 2 * time.Second
)

// killProcessTree 以默认宽限终止以 root 为根的进程树（先优雅终止，超时后强制终止）。
func killProcessTree(root treeMember) {
	terminateProcessTree(context.Background(), root, defaultTreeKillGrace)
}

// waitTreeGone 轮询等待进程树退出，返回进程树是否已全部退出。
// 进程树退出、grace 用尽或 ctx 取消时停止等待；grace 用尽或 ctx 取消时由调用方决定是否强制终止。
func waitTreeGone(ctx context.Context, alive func() bool, grace time.Duration) bool {
	deadline := time.Now().Add(grace)
	ticker := time.NewTicker(treePollInterval)
	defer ticker.Stop()
	for {
		if !alive() {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return !alive()
		case <-ticker.C:
		}
	}
}

// treeWaitContext 派生进程树优雅等待所用的 context，区分 ctx 被取消的两种原因：
//   - 主进程仍存活时 ctx 取消（控制器关闭、兜底强杀、终止超时）：立即取消，跳过剩余等待直接强制终止；
//   - 主进程已退出（Supervisor 确认退出后会取消 ctx）：残留子进程再保留 leftover 的收尾窗口，
//     避免包装脚本先退出时，仍在优雅关闭的真实服务被立刻强杀。
//
// 返回的 CancelFunc 必须调用以释放内部协程。
func treeWaitContext(ctx context.Context, handle *ProcessHandle, leftover time.Duration) (context.Context, context.CancelFunc) {
	treeCtx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-treeCtx.Done():
			return
		case <-handle.Done():
		case <-ctx.Done():
			if !handleExited(handle) {
				cancel()
				return
			}
		}
		timer := time.NewTimer(leftover)
		defer timer.Stop()
		select {
		case <-treeCtx.Done():
		case <-timer.C:
			cancel()
		}
	}()
	return treeCtx, cancel
}

// treeMember 是进程树中的一个成员。PID 在进程退出后可能被系统复用，
// 因此同时记录创建时间作为身份，等待与强制终止前都据此确认仍是同一个进程。
type treeMember struct {
	pid        int
	createTime int64 // 见 processCreateTime；0 表示采集时无法读取，只能按 PID 判断
}

func newTreeMember(pid int) treeMember {
	return treeMember{pid: pid, createTime: processCreateTime(pid)}
}

// alive 判断该成员是否仍是采集时的那个进程且尚未退出。
func (m treeMember) alive() bool {
	if model.IsZombie(m.pid) {
		return false
	}
	if m.createTime == 0 {
		exists, err := gopsprocess.PidExists(int32(m.pid))
		return err == nil && exists
	}
	// 采集时能读到创建时间而现在读不到，说明该进程已经退出（或该 PID 已属于另一个进程）。
	current := currentCreateTime(m.pid, m.createTime)
	return current != 0 && sameCreateTime(m.createTime, current)
}

// leftoverTree 记录一个实例的主进程退出后，它的进程树中仍在运行的成员。
//
// 主进程崩溃或被外部结束时，它启动的子进程不会跟着退出；如果直接拉起新实例，
// 旧的子进程仍占着端口和文件，新实例会反复启动失败。Supervisor 在主进程退出时记下这些成员，
// 并在下一次启动该进程之前终止它们。主进程退出后不再启动的情况（正常退出且策略不重启）不做处理：
// 用启动脚本拉起服务后脚本自身退出的用法依赖这一点。
type leftoverTree struct {
	leaderPID        int
	leaderCreateTime int64

	mu      sync.Mutex
	members []treeMember
}

// alivePids 返回登记的成员中仍然存活且身份未变的 PID。
func (t *leftoverTree) alivePids() []int {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	members := slices.Clone(t.members)
	t.mu.Unlock()
	var pids []int
	for _, member := range members {
		if member.alive() {
			pids = append(pids, member.pid)
		}
	}
	return pids
}

// refresh 补上登记之后新出现的成员，返回仍然存活的 PID。
// 登记的可能只是启动器：它随后拉起真正的服务再退出，只看登记过的成员会以为什么都没有留下。
func (t *leftoverTree) refresh() []int {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	for _, found := range collectNewLeftovers(t.leaderPID, t.leaderCreateTime, t.members) {
		if !slices.Contains(t.members, found) {
			t.members = append(t.members, found)
		}
	}
	t.mu.Unlock()
	return t.alivePids()
}

// terminate 终止仍然存活的成员（及其子孙）：先请求优雅退出，grace 用尽或 ctx 取消后强制终止。
// 返回未能终止的 PID。
func (t *leftoverTree) terminate(ctx context.Context, grace time.Duration) []int {
	// 终止期间仍可能有新进程出现（启动器收到请求前刚拉起了服务），第二轮把它们也收拾掉。
	remaining := t.refresh()
	for round := 0; round < 2 && len(remaining) > 0; round++ {
		if round > 0 {
			grace = min(grace, leftoverTreeGrace)
		}
		t.mu.Lock()
		members := slices.Clone(t.members)
		t.mu.Unlock()
		terminateLeftoverTree(ctx, t.leaderPID, members, grace)
		// 强制终止是异步生效的，稍等片刻，使随后的确认反映结果。
		deadline := time.Now().Add(2 * time.Second)
		for len(t.alivePids()) > 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		remaining = t.refresh()
	}
	return remaining
}

// reap 用于停止流程中主进程已经退出之后：成员最多再保留 leftoverTreeGrace，之后强制终止。
func (t *leftoverTree) reap(ctx context.Context) {
	if runtime.GOOS != "windows" {
		t.terminate(ctx, leftoverTreeGrace)
		return
	}
	// Windows 上的控制台程序收不到终止请求，terminate 会立即强制终止；
	// 它们可能正随主进程一起收尾，先给同样长的时间自行退出。
	waitTreeGone(ctx, func() bool { return len(t.alivePids()) > 0 }, leftoverTreeGrace)
	t.terminate(ctx, 0)
}
