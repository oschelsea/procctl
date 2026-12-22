package process

import (
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"

	gopsnet "github.com/shirou/gopsutil/v4/net"
	gopsprocess "github.com/shirou/gopsutil/v4/process"
)

// processEntry 进程快照中的一项。
type processEntry struct {
	pid     int
	cmdline string
}

// maxAncestorDepth 沿父进程链向上查找的层数上限，防止异常的父子关系造成死循环。
const maxAncestorDepth = 64

// 系统枚举入口。声明为变量仅为了让测试统计调用次数。
var (
	listProcessEntries = readProcessEntries
	listTCPListeners   = readTCPListeners
)

// systemSnapshot 一次遗留进程清理期间共享的系统快照。
// 枚举全部进程的命令行、读取 TCP 监听表都是开销较大的系统调用，按进程配置各做一遍时
// 耗时随配置数量线性增长；这里各自最多做一次，并且只在确实有配置需要时才做。
type systemSnapshot struct {
	procOnce  sync.Once
	procs     []processEntry
	protected map[int]string
	selfExe   string

	listenOnce sync.Once
	listeners  map[int][]int
}

func newSystemSnapshot() *systemSnapshot {
	return &systemSnapshot{}
}

func (s *systemSnapshot) loadProcesses() {
	s.procs = listProcessEntries()
	s.protected = controllerRelatedPids()
	if exe, err := os.Executable(); err == nil {
		s.selfExe = exe
	}
}

func (s *systemSnapshot) loadListeners() {
	s.listeners = listTCPListeners()
}

// processesMatching 返回命令行同时包含全部关键字的进程 PID。
// 控制器自身、它的祖先进程以及其他 procctl 进程不会出现在结果中，见 controllerRelation。
func (s *systemSnapshot) processesMatching(keywords []string) []int {
	valid := make([]string, 0, len(keywords))
	for _, keyword := range keywords {
		if strings.TrimSpace(keyword) != "" {
			valid = append(valid, keyword)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	s.procOnce.Do(s.loadProcesses)
	var pids []int
	for _, entry := range s.procs {
		if !containsAllKeywords(entry.cmdline, valid) {
			continue
		}
		if relation := s.controllerRelation(entry.pid); relation != "" {
			if entry.pid != os.Getpid() {
				slog.Info("命令行关键字匹配到与控制器相关的进程，已跳过；如非预期请使用更具体的 cleanup.commandLineKeywords",
					"pid", entry.pid, "relation", relation, "keywords", valid)
			}
			continue
		}
		pids = append(pids, entry.pid)
	}
	return pids
}

// listeningPids 返回监听指定 TCP 端口的进程 PID。
func (s *systemSnapshot) listeningPids(port int) []int {
	s.listenOnce.Do(s.loadListeners)
	return s.listeners[port]
}

// controllerRelation 说明进程与控制器的关系；无关时返回空串。
//
// 关键字是对命令行的模糊匹配，而控制器及其启动链的命令行里通常带有产品目录：
// 关键字取自目录名时，会匹配到正在等待启动结果的 `procctl start`、调用它的启动脚本，
// 乃至用户的登录 shell。这些进程不是受管实例，杀掉它们会让启动命令异常中断。
func (s *systemSnapshot) controllerRelation(pid int) string {
	if relation, ok := s.protected[pid]; ok {
		return relation
	}
	if s.selfExe == "" {
		return ""
	}
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return ""
	}
	exe, err := proc.Exe()
	if err != nil || exe == "" {
		return ""
	}
	if sameProcessExecutable(exe, s.selfExe) {
		return "procctl 进程"
	}
	return ""
}

// controllerRelatedPids 返回控制器自身及其祖先进程的 PID。
func controllerRelatedPids() map[int]string {
	related := map[int]string{os.Getpid(): "控制器自身"}
	child, err := gopsprocess.NewProcess(int32(os.Getpid()))
	if err != nil {
		return related
	}
	for depth := 0; depth < maxAncestorDepth; depth++ {
		ppid, err := child.Ppid()
		if err != nil || ppid <= 0 {
			break
		}
		if _, seen := related[int(ppid)]; seen {
			break
		}
		parent, err := gopsprocess.NewProcess(ppid)
		if err != nil {
			break
		}
		// 父进程必然早于子进程创建。不满足时说明真正的父进程已经退出、
		// 它的 PID 被无关进程复用（Windows 不会在父进程退出后更新子进程的父 PID）。
		childCreated, childErr := child.CreateTime()
		parentCreated, parentErr := parent.CreateTime()
		if childErr != nil || parentErr != nil || parentCreated > childCreated+createTimeSlack() {
			break
		}
		related[int(ppid)] = "控制器的祖先进程"
		child = parent
	}
	return related
}

// createTimeSlack 比较两个进程创建时间先后时允许的误差。
// Linux 上创建时间由开机时刻推算，两次读取之间可能相差一两秒（见 sameCreateTime）。
func createTimeSlack() int64 {
	if runtime.GOOS == "linux" {
		return 2000
	}
	return 0
}

func containsAllKeywords(cmdline string, keywords []string) bool {
	for _, keyword := range keywords {
		if !strings.Contains(cmdline, keyword) {
			return false
		}
	}
	return true
}

func readProcessEntries() []processEntry {
	procs, err := gopsprocess.Processes()
	if err != nil {
		slog.Warn("枚举系统进程失败，本次不按命令行关键字清理", "err", err)
		return nil
	}
	entries := make([]processEntry, 0, len(procs))
	for _, proc := range procs {
		cmdline, err := proc.Cmdline()
		if err != nil || cmdline == "" {
			continue
		}
		entries = append(entries, processEntry{pid: int(proc.Pid), cmdline: cmdline})
	}
	return entries
}

func readTCPListeners() map[int][]int {
	conns, err := gopsnet.Connections("tcp")
	if err != nil {
		slog.Error("查找端口连接时发生错误", "err", err)
		return nil
	}
	listeners := make(map[int][]int)
	for _, conn := range conns {
		if conn.Status == "LISTEN" && conn.Pid > 0 {
			port := int(conn.Laddr.Port)
			listeners[port] = append(listeners[port], int(conn.Pid))
		}
	}
	return listeners
}
