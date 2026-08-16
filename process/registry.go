package process

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"procctl/config"
)

// PidRecord PID 注册表记录。
type PidRecord struct {
	Name               string    `json:"name"`
	Pid                int       `json:"pid"`
	StartedAt          time.Time `json:"startedAt"`
	Generation         uint64    `json:"generation,omitempty"`
	ControllerInstance string    `json:"controllerInstance,omitempty"`
	CommandFingerprint string    `json:"commandFingerprint,omitempty"`
}

// PidRegistry 进程 PID 注册表，持久化在数据目录中。
// 控制器每启动一个进程就登记其 PID，停止/退出时移除。
// 清理遗留进程时优先依据注册表精确定位，避免按端口等模糊特征误杀无关进程。
type PidRegistry struct {
	path       string
	instanceID string

	mu      sync.RWMutex
	records map[string]PidRecord
}

// NewPidRegistry 创建并加载 PID 注册表。加载失败时重建空注册表。
func NewPidRegistry(path string) *PidRegistry {
	r := &PidRegistry{path: path, instanceID: newInstanceID(), records: map[string]PidRecord{}}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &r.records); err != nil {
			slog.Warn("PID 注册表文件损坏，将重建", "path", path, "err", err)
			r.records = map[string]PidRecord{}
		}
	}
	return r
}

// Record 登记进程 PID。
func (r *PidRegistry) Record(name string, pid int) {
	r.RecordProcess(name, pid, 0, "")
}

func (r *PidRegistry) RecordProcess(name string, pid int, generation uint64, fingerprint string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[name] = PidRecord{
		Name: name, Pid: pid, StartedAt: time.Now(), Generation: generation,
		ControllerInstance: r.instanceID, CommandFingerprint: fingerprint,
	}
	r.saveLocked()
}

func newInstanceID() string {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", data[:])
}

func commandFingerprint(command string, args []string, workingDir string) string {
	hash := sha256.New()
	_, _ = hash.Write([]byte(command))
	_, _ = hash.Write([]byte{0})
	for _, arg := range args {
		_, _ = hash.Write([]byte(arg))
		_, _ = hash.Write([]byte{0})
	}
	_, _ = hash.Write([]byte(workingDir))
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func launchFingerprint(spec config.ProcessSpec) string {
	command := buildSpecCommand(spec)
	if len(command) == 0 {
		return ""
	}
	return commandFingerprint(command[0], command[1:], spec.Exec.WorkingDir)
}

// Remove 移除进程登记记录。
func (r *PidRegistry) Remove(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.records[name]; ok {
		delete(r.records, name)
		r.saveLocked()
	}
}

// Get 返回指定进程的登记记录。
func (r *PidRegistry) Get(name string) (PidRecord, bool) {
	if r == nil {
		return PidRecord{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	rec, ok := r.records[name]
	return rec, ok
}

// All 返回所有登记记录的副本。
func (r *PidRegistry) All() []PidRecord {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]PidRecord, 0, len(r.records))
	for _, rec := range r.records {
		result = append(result, rec)
	}
	return result
}

// saveLocked 原子写入注册表文件（调用者需持有锁）。
func (r *PidRegistry) saveLocked() {
	data, err := json.MarshalIndent(r.records, "", "  ")
	if err != nil {
		slog.Warn("序列化 PID 注册表失败", "err", err)
		return
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		slog.Warn("写入 PID 注册表失败", "path", r.path, "err", err)
		return
	}
	if err := os.Rename(tmp, r.path); err != nil {
		slog.Warn("更新 PID 注册表失败", "path", r.path, "err", err)
	}
}
