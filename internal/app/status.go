package app

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"procctl/process"
)

const (
	// statusInterval 状态文件写入周期；statusFreshness 判定“控制器仍在运行”的新鲜度阈值。
	statusInterval  = 5 * time.Second
	statusFreshness = 30 * time.Second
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

	ioMu sync.Mutex

	stopOnce sync.Once
	stopCh   chan struct{}
}

// NewStatusWriter 创建状态写入器。
func NewStatusWriter(pm *process.ProcessManager, path, configFile string) *StatusWriter {
	return &StatusWriter{pm: pm, path: path, configFile: configFile, state: "STARTING", stopCh: make(chan struct{})}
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
		defer recoverPanic("状态文件写入")
		w.WriteNow()
		ticker := time.NewTicker(statusInterval)
		defer ticker.Stop()
		for {
			select {
			case <-w.stopCh:
				return
			case <-ticker.C:
				w.WriteNow()
			}
		}
	}()
}

// Stop 停止周期写入协程。
func (w *StatusWriter) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
}

// WriteNow 立即写入当前状态快照。
func (w *StatusWriter) WriteNow() {
	w.mu.Lock()
	state := w.state
	w.mu.Unlock()
	w.write(w.snapshot(state))
}

// WriteFinal 先停止周期写入，再写入最终状态快照（STOPPED），防止被后续周期写入覆盖。
func (w *StatusWriter) WriteFinal() {
	w.Stop()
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
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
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

// ReadControllerStatus 读取状态文件；不存在或损坏返回 nil。
func ReadControllerStatus(dir string) *ControllerStatus {
	data, err := os.ReadFile(filepath.Join(dir, StatusFileName))
	if err != nil {
		return nil
	}
	var st ControllerStatus
	if err := json.Unmarshal(data, &st); err != nil {
		return nil
	}
	return &st
}
