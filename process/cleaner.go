package process

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/config"
	"procctl/model"
)

// ProcessCleaner 进程清理服务，用于清理上次未正常关闭的进程。
// 优先依据 PID 注册表精确定位本控制器启动过的进程；
// 命令行关键字为用户显式配置的兜底匹配；仅监听健康检查端口的未知进程不会被杀，避免误杀。
type ProcessCleaner struct {
	registry *PidRegistry
}

// 遗留进程的来源。注册表来源已确认是本控制器启动的实例，按整棵进程树终止。
const (
	sourceRegistry = "PID注册表"
	sourceKeyword  = "命令行关键字"
	sourcePort     = "健康检查端口"
)

// CleanupSpecs 按不可变运行时配置清理旧控制器遗留的进程。
// 调用方必须持有实例锁：此时没有控制器在运行，注册表中仍存活的进程都是无人看管的遗留进程。
func (c *ProcessCleaner) CleanupSpecs(specs []config.ProcessSpec) {
	slog.Info("开始检查并清理上次未正常关闭的进程")
	c.terminateShutdownCommands()
	// 所有进程配置共用同一份系统快照，进程列表与监听表各自最多枚举一次。
	snapshot := newSystemSnapshot()
	var wg sync.WaitGroup
	configured := make(map[string]config.ProcessSpec, len(specs))
	for _, input := range specs {
		spec := input.Clone()
		configured[spec.Name] = spec
		if !spec.Enabled {
			continue
		}
		wg.Add(1)
		go func(spec config.ProcessSpec) {
			defer wg.Done()
			c.cleanupSpec(spec, snapshot)
		}(spec)
	}
	// 注册表中不属于任何启用配置的记录：进程已被禁用或已从配置中删除。
	// 新控制器不会再接管它们，上次启动的实例若仍在运行必须在这里终止，否则会一直无人看管。
	for _, rec := range c.registry.All() {
		if rec.ShutdownCommand {
			continue
		}
		spec, ok := configured[rec.Name]
		if ok && spec.Enabled {
			continue
		}
		wg.Add(1)
		go func(rec PidRecord) {
			defer wg.Done()
			if ok {
				c.cleanupUnmanagedRecord(rec, &spec)
			} else {
				c.cleanupUnmanagedRecord(rec, nil)
			}
		}(rec)
	}
	wg.Wait()
	slog.Info("进程清理检查完成")
}

// terminateShutdownCommands 终止上次没有执行完的 shutdown.command：控制器在它结束之前被强制终止时，它会继续运行，
// 随后可能把关闭请求发给新启动的实例。必须在其他清理之前完成，清理本身也可能再次执行 shutdown.command。
func (c *ProcessCleaner) terminateShutdownCommands() {
	for _, rec := range c.registry.All() {
		if !rec.ShutdownCommand {
			continue
		}
		command := treeMember{pid: rec.Pid, createTime: rec.CreateTime}
		if command.alive() {
			slog.Warn("上次执行的 shutdown.command 仍在运行，将其终止，避免影响随后启动的实例", "name", rec.Name, "pid", rec.Pid)
			forceKillTree(rec.Pid)
			for deadline := time.Now().Add(3 * time.Second); command.alive() && time.Now().Before(deadline); {
				time.Sleep(20 * time.Millisecond)
			}
		}
		if command.alive() {
			slog.Error("上次执行的 shutdown.command 未能终止", "name", rec.Name, "pid", rec.Pid)
			continue
		}
		c.registry.RemoveShutdownCommand(rec.Name, rec.Pid)
	}
}

func (c *ProcessCleaner) cleanupSpec(spec config.ProcessSpec, snapshot *systemSnapshot) {
	orphans := map[int]orphanProcess{}
	if rec, ok := c.registry.Get(spec.Name); ok {
		for _, member := range c.confirmedRecordMembers(rec, &spec) {
			orphans[member.pid] = orphanProcess{member, sourceRegistry}
		}
		if len(orphans) == 0 {
			c.registry.Remove(spec.Name)
		}
	}
	for _, pid := range snapshot.processesMatching(spec.Cleanup.CommandLineKeywords) {
		if _, exists := orphans[pid]; !exists {
			orphans[pid] = orphanProcess{newTreeMember(pid), sourceKeyword}
		}
	}
	if spec.Health.Type != config.HealthDisabled {
		if _, portText, err := net.SplitHostPort(spec.Health.Address); err == nil {
			if port, parseErr := strconv.Atoi(portText); parseErr == nil && port > 0 {
				for _, pid := range snapshot.listeningPids(port) {
					if _, exists := orphans[pid]; exists {
						continue
					}
					if spec.Cleanup.ByPort {
						orphans[pid] = orphanProcess{newTreeMember(pid), sourcePort}
					} else {
						slog.Warn("端口上存在未知监听进程，为避免误杀已跳过", "name", spec.Name, "port", port, "pid", pid)
					}
				}
			}
		}
	}
	c.terminateOrphans(spec, orphans)
}

// orphanProcess 一个待终止的遗留进程：确认时的身份与来源。
// 等待优雅退出期间原进程可能退出、PID 被复用，之后的每一步都按身份判断它是否仍在运行。
type orphanProcess struct {
	treeMember
	source string
}

// terminateOrphans 终止已确认的遗留进程：先执行 shutdown.command（如有）并等待其生效，
// 仍存活的再按来源终止。登记的进程全部退出后移除登记。
func (c *ProcessCleaner) terminateOrphans(spec config.ProcessSpec, orphans map[int]orphanProcess) {
	if len(orphans) == 0 {
		return
	}
	signalGrace := spec.Shutdown.Timeout
	if spec.Shutdown.Command != "" {
		gracefulDeadline := time.Now().Add(spec.Shutdown.Timeout)
		ctx, cancel := context.WithTimeout(context.Background(), spec.Shutdown.Timeout)
		requested := runShutdownCommand(ctx, spec, c.registry)
		cancel()
		if requested {
			// 与运行期停止一致：命令返回后在 shutdown.timeout 的剩余时长内等待遗留进程自行退出，
			// 仍存活的才进入下面的终止流程，避免刚发出关闭请求就被强杀。
			for anyOrphanAlive(orphans) && time.Now().Before(gracefulDeadline) {
				time.Sleep(100 * time.Millisecond)
			}
			// 优雅时长已在命令阶段用完，终止信号之后只保留固定的短宽限。
			signalGrace = postCommandSignalGrace
		}
	}
	for pid, orphan := range orphans {
		slog.Info("发现遗留进程", "name", spec.Name, "pid", pid, "source", orphan.source)
		c.shutdownProcess(orphan.treeMember, signalGrace, orphan.source == sourceRegistry)
	}
	registered, remaining := false, false
	for _, orphan := range orphans {
		if orphan.source == sourceRegistry {
			registered = true
			remaining = remaining || orphan.alive()
		}
	}
	if registered && !remaining {
		c.registry.Remove(spec.Name)
	}
}

// cleanupUnmanagedRecord 处理注册表中不属于任何启用配置的记录。
// spec 为 nil 表示进程已从配置中删除，否则表示进程已被禁用。
func (c *ProcessCleaner) cleanupUnmanagedRecord(rec PidRecord, spec *config.ProcessSpec) {
	confirmed := c.confirmedRecordMembers(rec, spec)
	if len(confirmed) == 0 {
		c.registry.Remove(rec.Name)
		return
	}
	pids := make([]int, 0, len(confirmed))
	orphans := make(map[int]orphanProcess, len(confirmed))
	for _, member := range confirmed {
		pids = append(pids, member.pid)
		orphans[member.pid] = orphanProcess{member, sourceRegistry}
	}
	if spec != nil {
		slog.Warn("进程已被禁用，但上次由本控制器启动的实例仍在运行，将其终止", "name", rec.Name, "pids", pids)
		c.terminateOrphans(*spec, orphans)
		return
	}
	slog.Warn("进程已从配置中删除，但上次由本控制器启动的实例仍在运行，将其终止", "name", rec.Name, "pids", pids)
	for _, member := range confirmed {
		c.shutdownProcess(member, 0, true)
	}
	if !anyOrphanAlive(orphans) {
		c.registry.Remove(rec.Name)
	}
}

// confirmedRecordMembers 返回注册记录中身份已确认、仍在运行的进程：
// 实例的主进程，以及主进程退出后登记的残留子进程（见 PidRecord.Leftovers）。
func (c *ProcessCleaner) confirmedRecordMembers(rec PidRecord, spec *config.ProcessSpec) []treeMember {
	var members []treeMember
	if rec.Pid > 0 && c.confirmRegisteredProcess(rec, spec) {
		leader := treeMember{pid: rec.Pid, createTime: rec.CreateTime}
		if leader.createTime == 0 {
			leader = newTreeMember(rec.Pid) // 旧格式记录没有创建时间，取刚确认过的这个进程的
		}
		members = append(members, leader)
	}
	for _, leftover := range rec.Leftovers {
		member := treeMember{pid: leftover.Pid, createTime: leftover.CreateTime}
		if member.pid <= 0 || member.createTime <= 0 {
			continue
		}
		if member.alive() {
			slog.Warn("上次运行时主进程已退出，但它启动的子进程仍在运行，将其终止", "name", rec.Name, "pid", member.pid)
			members = append(members, member)
		}
	}
	return members
}

func anyOrphanAlive(orphans map[int]orphanProcess) bool {
	for _, orphan := range orphans {
		if orphan.alive() {
			return true
		}
	}
	return false
}

// confirmRegisteredProcess 判断注册记录对应的进程是否仍在运行，且确实是本控制器当初启动的那个实例。
// 返回 false 时调用方会移除该记录；凡是“进程存活但未被清理”的情况这里都会留下 WARN 日志，
// 否则遗留进程占用端口导致新实例反复启动失败时无从排查。
//
// 身份以“PID + 登记时的操作系统创建时间”为准。它不依赖可执行文件路径和命令行，因此通过脚本
// 启动（实际可执行文件是解释器）、启动参数或版本号变化后的实例同样可以被识别和清理。
// spec 为 nil 表示配置中已没有该进程，仅影响缺少创建时间的旧格式记录。
func (c *ProcessCleaner) confirmRegisteredProcess(rec PidRecord, spec *config.ProcessSpec) bool {
	if !model.IsPidAlive(rec.Pid) {
		return false
	}
	if rec.CreateTime > 0 {
		actual := currentCreateTime(rec.Pid, rec.CreateTime)
		if actual == 0 {
			slog.Warn("无法读取进程创建时间，不能确认 PID 注册记录的身份，为避免误杀未清理；若确为遗留进程请手动终止",
				"name", rec.Name, "pid", rec.Pid)
			return false
		}
		if !sameCreateTime(rec.CreateTime, actual) {
			slog.Warn("PID 注册记录的创建时间与当前进程不符，判定登记的实例已退出、该 PID 已被其他进程复用，未清理",
				"name", rec.Name, "pid", rec.Pid, "recordedCreateTime", rec.CreateTime, "actualCreateTime", actual)
			return false
		}
		return true
	}
	// 旧格式记录没有登记创建时间，只能退回到“启动时刻接近 + 命令行一致”的校验。
	if spec == nil {
		slog.Warn("PID 注册记录缺少创建时间且配置中已无该进程，无法确认身份，为避免误杀未清理；若确为遗留进程请手动终止",
			"name", rec.Name, "pid", rec.Pid)
		return false
	}
	if !c.verifyLegacyRecord(rec, *spec) {
		slog.Warn("旧格式 PID 注册记录未通过创建时间或命令行校验，为避免误杀未清理；若确为遗留进程请手动终止",
			"name", rec.Name, "pid", rec.Pid)
		return false
	}
	return true
}

// verifyLegacyRecord 校验不含创建时间的旧格式记录：登记时刻须与进程创建时间接近，且命令行与当前配置一致。
func (c *ProcessCleaner) verifyLegacyRecord(rec PidRecord, spec config.ProcessSpec) bool {
	if !c.verifyRegisteredProcess(rec) {
		return false
	}
	if rec.CommandFingerprint == "" {
		return c.verifyProcessCommand(rec.Pid, spec)
	}
	return rec.CommandFingerprint == launchFingerprint(spec) && c.verifyProcessCommand(rec.Pid, spec)
}

func (c *ProcessCleaner) verifyProcessCommand(pid int, spec config.ProcessSpec) bool {
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return false
	}
	actualExecutable, err := proc.Exe()
	if err != nil || actualExecutable == "" {
		slog.Warn("无法验证注册进程的可执行文件，为避免误杀已跳过", "name", spec.Name, "pid", pid, "err", err)
		return false
	}
	command := buildSpecCommand(spec)
	if len(command) == 0 || !sameProcessExecutable(actualExecutable, command[0]) {
		return false
	}
	actualArgs, err := proc.CmdlineSlice()
	if err != nil || len(actualArgs) == 0 {
		slog.Warn("无法验证注册进程的命令行，为避免误杀已跳过", "name", spec.Name, "pid", pid, "err", err)
		return false
	}
	position := 1
	for _, expected := range command[1:] {
		matched := false
		for position < len(actualArgs) {
			if normalizeCommandArg(actualArgs[position]) == normalizeCommandArg(expected) {
				matched = true
				position++
				break
			}
			position++
		}
		if !matched {
			return false
		}
	}
	return true
}

func sameProcessExecutable(actual, expected string) bool {
	if resolved, err := exec.LookPath(expected); err == nil {
		expected = resolved
	}
	actual = canonicalExecutablePath(actual)
	expected = canonicalExecutablePath(expected)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(actual, expected)
	}
	return actual == expected
}

func canonicalExecutablePath(path string) string {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	return filepath.Clean(path)
}

func normalizeCommandArg(arg string) string {
	return strings.Trim(strings.TrimSpace(arg), "\"'")
}

// findProcessesByKeywords 按命令行关键字查找进程 PID（单次查询；清理流程使用共享快照）。
func (c *ProcessCleaner) findProcessesByKeywords(keywords []string) []int {
	return newSystemSnapshot().processesMatching(keywords)
}

// NewProcessCleaner 创建进程清理服务。registry 可为 nil。
func NewProcessCleaner(registry *PidRegistry) *ProcessCleaner {
	return &ProcessCleaner{registry: registry}
}

// verifyRegisteredProcess 用登记时刻与进程创建时间的接近程度校验旧格式记录，防止 PID 复用导致误杀。
func (c *ProcessCleaner) verifyRegisteredProcess(rec PidRecord) bool {
	proc, err := gopsprocess.NewProcess(int32(rec.Pid))
	if err != nil {
		return false
	}
	createTime, err := proc.CreateTime()
	if err != nil || createTime <= 0 {
		slog.Warn("无法验证 PID 注册记录的进程创建时间，为避免 PID 复用误杀已跳过", "pid", rec.Pid, "err", err)
		return false
	}
	delta := rec.StartedAt.UnixMilli() - createTime
	if delta < 0 {
		delta = -delta
	}
	return delta < 5000
}

// findProcessesByPort 通过端口查找监听进程 PID（单次查询；清理流程使用共享快照）。
func (c *ProcessCleaner) findProcessesByPort(port int) []int {
	return newSystemSnapshot().listeningPids(port)
}

// shutdownProcess 关闭进程（先优雅关闭，失败则强制关闭）。
// treeKill 为 true 时按整棵进程树终止（用于注册表来源、可能是包装器进程的 PID）。
func (c *ProcessCleaner) shutdownProcess(target treeMember, gracefulTimeout time.Duration, treeKill bool) {
	pid := target.pid
	if !target.alive() && !treeKill {
		slog.Debug(fmt.Sprintf("进程不存在，PID: %d", pid))
		return
	}

	if gracefulTimeout <= 0 {
		gracefulTimeout = 5 * time.Second
	}
	if gracefulTimeout < time.Second {
		gracefulTimeout = time.Second
	}

	if treeKill {
		// 与运行期停止一致：发出终止信号后按 shutdown.timeout 等待进程树退出，到期才强制终止。
		terminateProcessTree(context.Background(), target, gracefulTimeout)
		deadline := time.Now().Add(3 * time.Second)
		for target.alive() && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if target.alive() {
			slog.Warn(fmt.Sprintf("终止进程树超时，PID: %d", pid))
		} else {
			slog.Info(fmt.Sprintf("进程树已终止，PID: %d", pid))
		}
		return
	}

	// 关键字来源的进程不一定由本控制器启动，只终止单个进程本身，
	// 不连带其子进程，避免影响无关进程树。
	if killProcessGracefully(pid) {
		slog.Info(fmt.Sprintf("尝试优雅关闭进程，PID: %d, 超时时间: %s", pid, gracefulTimeout))
		deadline := time.Now().Add(gracefulTimeout)
		for target.alive() && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !target.alive() {
			slog.Info(fmt.Sprintf("进程已优雅关闭，PID: %d", pid))
			return
		}
	}

	slog.Info(fmt.Sprintf("强制关闭进程，PID: %d", pid))
	forceKillProcess(pid)

	deadline := time.Now().Add(3 * time.Second)
	for target.alive() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if target.alive() {
		slog.Warn(fmt.Sprintf("强制关闭进程超时，PID: %d", pid))
	}
}
