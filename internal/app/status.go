package app

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"procctl/process"
)

const (
	statusInterval  = 5 * time.Second
	statusFreshness = 30 * time.Second
)

type ProcessStatusEntry struct {
	Name          string               `json:"name"`
	DisplayName   string               `json:"displayName"`
	Enabled       bool                 `json:"enabled"`
	Status        process.Phase        `json:"status"`
	DesiredState  process.DesiredState `json:"desiredState"`
	Health        process.HealthState  `json:"health"`
	PID           int                  `json:"pid"`
	Generation    uint64               `json:"generation"`
	StartedAt     time.Time            `json:"startedAt,omitempty"`
	UpdatedAt     time.Time            `json:"updatedAt"`
	RestartCount  int                  `json:"restartCount"`
	NextRestartAt time.Time            `json:"nextRestartAt,omitempty"`
	LastExit      *process.ExitInfo    `json:"lastExit,omitempty"`
	LastError     string               `json:"lastError,omitempty"`
}

type ControllerStatus struct {
	SchemaVersion int                  `json:"schemaVersion"`
	ControllerPid int                  `json:"controllerPid"`
	State         string               `json:"state"`
	ConfigFile    string               `json:"configFile"`
	UpdatedAt     time.Time            `json:"updatedAt"`
	Processes     []ProcessStatusEntry `json:"processes"`
}

func (st *ControllerStatus) IsFresh() bool {
	if st == nil || st.UpdatedAt.IsZero() {
		return false
	}
	age := time.Since(st.UpdatedAt)
	return age >= 0 && age <= statusFreshness
}

type StatusWriter struct {
	controller *process.Controller
	path       string
	configFile string

	mu      sync.Mutex
	state   string
	started bool
	ioMu    sync.Mutex

	startOnce sync.Once
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

func NewStatusWriter(controller *process.Controller, path, configFile string) *StatusWriter {
	return &StatusWriter{
		controller: controller,
		path:       path,
		configFile: configFile,
		state:      "STARTING",
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
}

func (w *StatusWriter) SetState(state string) {
	w.mu.Lock()
	w.state = state
	w.mu.Unlock()
}

func (w *StatusWriter) Start() {
	w.startOnce.Do(func() {
		w.mu.Lock()
		w.started = true
		w.mu.Unlock()
		go func() {
			defer close(w.doneCh)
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
	})
}

func (w *StatusWriter) Stop() {
	w.stopOnce.Do(func() { close(w.stopCh) })
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started {
		// 等待写入协程退出；IO 卡住时也不阻塞关闭流程
		select {
		case <-w.doneCh:
		case <-time.After(5 * time.Second):
			slog.Warn("等待状态写入协程退出超时")
		}
	}
}

func (w *StatusWriter) WriteNow() {
	w.mu.Lock()
	state := w.state
	w.mu.Unlock()
	w.write(w.snapshot(state))
}

func (w *StatusWriter) Snapshot() *ControllerStatus {
	w.mu.Lock()
	state := w.state
	w.mu.Unlock()
	return w.snapshot(state)
}

func (w *StatusWriter) WriteFinal() {
	w.Stop()
	w.mu.Lock()
	w.state = "STOPPED"
	w.mu.Unlock()
	w.write(w.snapshot("STOPPED"))
}

func (w *StatusWriter) snapshot(state string) *ControllerStatus {
	snapshots := w.controller.Snapshots()
	entries := make([]ProcessStatusEntry, 0, len(snapshots))
	for _, snapshot := range snapshots {
		entries = append(entries, ProcessStatusEntry{
			Name:          snapshot.Name,
			DisplayName:   snapshot.DisplayName,
			Enabled:       snapshot.Enabled,
			Status:        snapshot.Phase,
			DesiredState:  snapshot.DesiredState,
			Health:        snapshot.Health,
			PID:           snapshot.PID,
			Generation:    snapshot.Generation,
			StartedAt:     snapshot.StartedAt,
			UpdatedAt:     snapshot.UpdatedAt,
			RestartCount:  snapshot.RestartCount,
			NextRestartAt: snapshot.NextRestartAt,
			LastExit:      snapshot.LastExit,
			LastError:     snapshot.LastError,
		})
	}
	return &ControllerStatus{
		SchemaVersion: 2,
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
	if err := os.MkdirAll(filepath.Dir(w.path), 0755); err != nil {
		slog.Warn("创建状态目录失败", "path", w.path, "err", err)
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
