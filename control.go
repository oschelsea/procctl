package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"procctl/model"
	"procctl/process"
)

const (
	statusFileName  = "status.json"
	controlFileName = "control"

	// statusInterval 状态文件写入周期；statusFreshness 判定“控制器仍在运行”的新鲜度阈值。
	statusInterval  = 5 * time.Second
	statusFreshness = 30 * time.Second

	// startWaitTimeout 启动操作等待控制器就绪的超时；stopWaitTimeout 停止操作等待控制器退出的超时。
	startWaitTimeout = 60 * time.Second
	stopWaitTimeout  = 120 * time.Second
)

// ProcessStatusEntry 状态文件中的单个进程条目。
type ProcessStatusEntry struct {
	Name         string `json:"name"`
	DisplayName  string `json:"displayName"`
	Enabled      bool   `json:"enabled"`
	Status       string `json:"status"`
	Pid          int    `json:"pid"`
	StartTime    string `json:"startTime,omitempty"`
	RestartCount int    `json:"restartCount"`
}

// ControllerStatus 控制器状态快照，持久化到数据目录的 status.json，
// 供脚本、监控系统与 status 操作读取。
type ControllerStatus struct {
	ControllerPid int                  `json:"controllerPid"`
	State         string               `json:"state"` // STARTING / RUNNING / STOPPING / STOPPED
	ConfigFile    string               `json:"configFile"`
	UpdatedAt     time.Time            `json:"updatedAt"`
	Processes     []ProcessStatusEntry `json:"processes"`
}

// IsFresh 判断状态是否新鲜（控制器仍在周期性写入）。
func (st *ControllerStatus) IsFresh() bool {
	return st != nil && time.Since(st.UpdatedAt) <= statusFreshness
}

// StatusWriter 周期性将状态快照写入状态文件（临时文件 + 原子重命名）。
type StatusWriter struct {
	pm         *process.ProcessManager
	path       string
	configFile string

	mu    sync.Mutex
	state string
}

func newStatusWriter(pm *process.ProcessManager, path, configFile string) *StatusWriter {
	return &StatusWriter{pm: pm, path: path, configFile: configFile, state: "STARTING"}
}

// SetState 更新控制器阶段状态（RUNNING/STOPPING/STOPPED）。
func (w *StatusWriter) SetState(state string) {
	w.mu.Lock()
	w.state = state
	w.mu.Unlock()
}

// Start 启动周期写入协程，并立即写入一次（便于启动操作尽快感知控制器已就绪）。
func (w *StatusWriter) Start() {
	go func() {
		w.WriteNow()
		ticker := time.NewTicker(statusInterval)
		defer ticker.Stop()
		for range ticker.C {
			w.WriteNow()
		}
	}()
}

// WriteNow 立即写入当前状态快照。
func (w *StatusWriter) WriteNow() {
	w.mu.Lock()
	state := w.state
	w.mu.Unlock()
	w.write(w.snapshot(state))
}

// WriteFinal 关闭前写入最终状态快照（STOPPED）。
func (w *StatusWriter) WriteFinal() {
	w.mu.Lock()
	w.state = "STOPPED"
	w.mu.Unlock()
	w.write(w.snapshot("STOPPED"))
}

func (w *StatusWriter) snapshot(state string) *ControllerStatus {
	entries := make([]ProcessStatusEntry, 0, len(w.pm.GetAllProcesses()))
	for _, p := range w.pm.GetAllProcesses() {
		cfg := p.Config()
		entry := ProcessStatusEntry{
			Name:         cfg.Name,
			DisplayName:  cfg.DisplayName,
			Enabled:      cfg.IsEnabled(),
			Status:       p.GetStatus().String(),
			Pid:          p.GetPid(),
			RestartCount: p.GetRestartCount(),
		}
		if st := p.GetStartTime(); !st.IsZero() {
			entry.StartTime = st.Format("2006-01-02 15:04:05")
		}
		entries = append(entries, entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return &ControllerStatus{
		ControllerPid: os.Getpid(),
		State:         state,
		ConfigFile:    w.configFile,
		UpdatedAt:     time.Now(),
		Processes:     entries,
	}
}

func (w *StatusWriter) write(st *ControllerStatus) {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		slog.Warn("序列化状态文件失败", "err", err)
		return
	}
	tmp := w.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		slog.Warn("写入状态文件失败", "path", w.path, "err", err)
		return
	}
	if err := os.Rename(tmp, w.path); err != nil {
		slog.Warn("更新状态文件失败", "path", w.path, "err", err)
	}
}

// readControllerStatus 读取状态文件；不存在或损坏返回 nil。
func readControllerStatus(dir string) *ControllerStatus {
	data, err := os.ReadFile(filepath.Join(dir, statusFileName))
	if err != nil {
		return nil
	}
	var st ControllerStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil
	}
	return &st
}

// writeControlCommand 原子写入控制命令（临时文件 + 重命名，避免读到半截内容）。
func writeControlCommand(dir, command string) error {
	target := filepath.Join(dir, controlFileName)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, []byte(command+"\n"), 0644); err != nil {
		return err
	}
	return os.Rename(tmp, target)
}

// controlLoop 监听控制文件并执行命令（守护进程模式）。
// 支持的命令：shutdown / stop-all / start <name> / stop <name> / restart <name> / status。
func controlLoop(controlPath string, pm *process.ProcessManager, autoRestarter *process.AutoRestarter,
	sw *StatusWriter, shutdownCh chan<- string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		data, err := os.ReadFile(controlPath)
		if err != nil {
			continue
		}
		// 先删除再执行，避免同一命令被重复执行
		_ = os.Remove(controlPath)
		command := strings.TrimSpace(string(data))
		if command == "" {
			continue
		}
		slog.Info("收到控制命令: " + command)

		parts := strings.SplitN(command, " ", 2)
		cmd := strings.ToLower(parts[0])
		arg := ""
		if len(parts) > 1 {
			arg = strings.TrimSpace(parts[1])
		}

		switch cmd {
		case "shutdown":
			shutdownCh <- "控制文件"
			return
		case "stop-all":
			pm.StopAll()
		case "start":
			if arg != "" {
				pm.StartProcess(arg)
			}
		case "stop":
			if arg != "" {
				pm.StopProcess(arg)
			}
		case "restart":
			if arg != "" {
				pm.RestartProcess(arg)
			}
		case "status":
			sw.WriteNow()
		default:
			slog.Warn("忽略未知控制命令: " + command)
		}
	}
}

// printStatusTable 以易读格式输出状态快照。
func printStatusTable(st *ControllerStatus) {
	fmt.Printf("控制器: PID %d, 阶段: %s, 状态更新时间: %s\n",
		st.ControllerPid, st.State, st.UpdatedAt.Format("2006-01-02 15:04:05"))
	fmt.Printf("配置文件: %s\n", st.ConfigFile)
	fmt.Println("进程列表:")
	for _, e := range st.Processes {
		fmt.Printf("  %-24s %-10s pid=%-8d 重启次数=%-4d 启动时间=%s\n",
			e.Name, e.Status, e.Pid, e.RestartCount, orDash(e.StartTime))
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// runStartOperation 以后台守护进程方式启动控制器，并等待其就绪。
func runStartOperation(configFile, dir string) int {
	if st := readControllerStatus(dir); st.IsFresh() && model.IsPidAlive(st.ControllerPid) {
		fmt.Printf("控制器已在运行（PID: %d），无需重复启动\n", st.ControllerPid)
		printStatusTable(st)
		return 0
	}

	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法定位当前可执行文件:", err)
		return 1
	}

	// 守护进程的控制台输出落到独立文件，避免丢失启动期错误信息
	logDir := os.Getenv("loggingDir")
	if logDir == "" {
		logDir = "logs"
	}
	if err := os.MkdirAll(logDir, 0755); err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法创建日志目录:", err)
		return 1
	}
	consoleLog, err := os.OpenFile(filepath.Join(logDir, "procctl.console.log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：无法打开控制台日志文件:", err)
		return 1
	}
	defer consoleLog.Close()

	cmd := newDetachedCommand(self, configFile, "--daemon")
	cmd.Stdout = consoleLog
	cmd.Stderr = consoleLog
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "错误：启动控制器失败:", err)
		return 1
	}
	daemonPid := cmd.Process.Pid
	fmt.Printf("正在启动进程控制器（PID: %d），等待就绪...\n", daemonPid)

	deadline := time.Now().Add(startWaitTimeout)
	for time.Now().Before(deadline) {
		if !model.IsPidAlive(daemonPid) {
			fmt.Fprintf(os.Stderr, "错误：控制器进程已退出（配置错误或端口冲突等），请查看日志: %s\n",
				filepath.Join(logDir, "procctl.log"))
			return 1
		}
		if st := readControllerStatus(dir); st.IsFresh() && st.ControllerPid == daemonPid && st.State != "STARTING" {
			fmt.Println("进程控制器已启动")
			printStatusTable(st)
			return 0
		}
		time.Sleep(500 * time.Millisecond)
	}
	// 控制器已在运行但进程仍在启动中（如等待依赖健康检查），不视为失败
	if st := readControllerStatus(dir); st.IsFresh() && model.IsPidAlive(daemonPid) {
		fmt.Println("进程控制器已启动，进程仍在启动中（如等待依赖的健康检查），可稍后用 status 查看")
		printStatusTable(st)
		return 0
	}
	fmt.Fprintln(os.Stderr, "错误：等待控制器就绪超时，请查看日志: "+filepath.Join(logDir, "procctl.log"))
	return 1
}

// runStopOperation 请求守护进程优雅退出并等待；超时后可用 --force 强制结束。
func runStopOperation(configFile, dir string, force bool) int {
	st := readControllerStatus(dir)
	if !st.IsFresh() || !model.IsPidAlive(st.ControllerPid) {
		// 控制器不在运行：直接清理可能残留的孤儿进程，
		// 保证 stop 执行完后“没有任何受管进程在跑”（幂等终态）
		fmt.Println("进程控制器未在运行，清理可能残留的进程...")
		return runCleanupLocked(configFile, dir)
	}

	fmt.Printf("正在请求进程控制器优雅关闭（PID: %d），等待所有进程停止...\n", st.ControllerPid)
	if err := writeControlCommand(dir, "shutdown"); err != nil {
		fmt.Fprintln(os.Stderr, "错误：写入控制命令失败:", err)
		return 1
	}

	controllerPid := st.ControllerPid
	deadline := time.Now().Add(stopWaitTimeout)
	for time.Now().Before(deadline) {
		if !model.IsPidAlive(controllerPid) {
			fmt.Println("进程控制器已退出，所有受管进程已停止")
			return 0
		}
		time.Sleep(500 * time.Millisecond)
	}

	if !force {
		fmt.Fprintln(os.Stderr, "错误：等待控制器退出超时，可用 stop --force 强制结束并清理")
		return 1
	}

	slog.Warn("等待控制器退出超时，强制结束控制器进程", "pid", controllerPid)
	if p, err := os.FindProcess(controllerPid); err == nil {
		_ = p.Kill()
	}
	forceDeadline := time.Now().Add(5 * time.Second)
	for model.IsPidAlive(controllerPid) && time.Now().Before(forceDeadline) {
		time.Sleep(100 * time.Millisecond)
	}

	// 强制结束后兜底清理可能残留的受管进程
	fmt.Println("执行兜底清理检查...")
	return runCleanupLocked(configFile, dir)
}

// runStatusOperation 输出当前状态快照。
func runStatusOperation(dir string) int {
	st := readControllerStatus(dir)
	if st == nil {
		fmt.Println("进程控制器未运行（无状态文件）")
		return 1
	}
	printStatusTable(st)
	if !st.IsFresh() || !model.IsPidAlive(st.ControllerPid) {
		fmt.Println("注意：状态信息已过期，控制器可能未在运行")
	}
	return 0
}

// runRestartOperation 先停止再启动控制器。
func runRestartOperation(configFile, dir string, force bool) int {
	if code := runStopOperation(configFile, dir, force); code != 0 {
		return code
	}
	return runStartOperation(configFile, dir)
}

// runCleanupLocked 持有实例锁执行独立清理。
// 与控制器共用同一把锁：控制器存活时拒绝清理，防止误杀正在管理的进程。
func runCleanupLocked(configFile, dir string) int {
	lock := flock.New(filepath.Join(dir, lockFileName))
	locked, err := lock.TryLock()
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：获取进程锁失败:", err)
		return 1
	}
	if !locked {
		fmt.Fprintln(os.Stderr, "进程控制器正在运行，拒绝执行清理（请先 stop）")
		return 1
	}
	defer func() { _ = lock.Unlock() }()

	cfg, err := loadConfig(configFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "错误：加载配置失败，无法清理:", err)
		return 1
	}

	registry := process.NewPidRegistry(filepath.Join(dir, pidRegistryFileName))
	pm := process.NewProcessManager()
	pm.SetPidRegistry(registry)
	pm.Initialize(cfg.Processes)

	cleaner := process.NewProcessCleaner(registry)
	cleaner.CleanupOrphanedProcesses(pm)
	return 0
}
