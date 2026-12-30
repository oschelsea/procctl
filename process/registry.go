package process

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"sync"
	"time"

	"procctl/config"
	"procctl/internal/atomicfile"
)

// PidRecord PID 注册表记录。
type PidRecord struct {
	Name      string    `json:"name"`
	Pid       int       `json:"pid"`
	StartedAt time.Time `json:"startedAt"`
	// CreateTime 登记时的进程创建时间，与 PID 一起构成进程身份（见 processCreateTime）。
	// 0 表示登记时未能读取，或记录由不含该字段的旧版本写入。
	CreateTime         int64  `json:"createTime,omitempty"`
	Generation         uint64 `json:"generation,omitempty"`
	ControllerInstance string `json:"controllerInstance,omitempty"`
	CommandFingerprint string `json:"commandFingerprint,omitempty"`
	// Leftovers 实例主进程已经退出、但它启动的子进程仍在运行时，登记这些子进程的身份。
	// 此时 Pid 为 0。控制器在下次启动该进程之前终止它们；控制器自身先退出的，由下次启动清理处理。
	Leftovers []ProcessIdentity `json:"leftovers,omitempty"`
	// ShutdownCommand 表示登记的是该进程正在执行的 shutdown.command，而不是它的实例（见 RecordShutdownCommand）。
	ShutdownCommand bool `json:"shutdownCommand,omitempty"`
}

// ProcessIdentity 以“PID + 操作系统创建时间”标识一个进程。
type ProcessIdentity struct {
	Pid        int   `json:"pid"`
	CreateTime int64 `json:"createTime"`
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
			r.records = nil
		}
	} else if !os.IsNotExist(err) {
		slog.Warn("无法读取 PID 注册表，上次遗留的进程可能无法识别", "path", path, "err", err)
	}
	// 内容为 null 的文件能成功解析，但得到的是 nil map。
	if r.records == nil {
		r.records = map[string]PidRecord{}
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
	startedAt := time.Now()
	createTime := processCreateTime(pid)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[name] = PidRecord{
		Name: name, Pid: pid, StartedAt: startedAt, CreateTime: createTime, Generation: generation,
		ControllerInstance: r.instanceID, CommandFingerprint: fingerprint,
	}
	r.saveLocked()
}

// RecordLeftovers 把 name 的登记替换为“主进程已退出、以下进程仍在运行”。
func (r *PidRegistry) RecordLeftovers(name string, members []treeMember) {
	if r == nil {
		return
	}
	leftovers := make([]ProcessIdentity, 0, len(members))
	for _, member := range members {
		// 没有创建时间就无法在日后确认身份，不登记，避免 PID 复用后误杀。
		if member.pid > 0 && member.createTime > 0 {
			leftovers = append(leftovers, ProcessIdentity{Pid: member.pid, CreateTime: member.createTime})
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(leftovers) == 0 {
		if _, ok := r.records[name]; ok {
			delete(r.records, name)
			r.saveLocked()
		}
		return
	}
	r.records[name] = PidRecord{Name: name, StartedAt: time.Now(), ControllerInstance: r.instanceID, Leftovers: leftovers}
	r.saveLocked()
}

// shutdownCommandKey 是 shutdown.command 的登记在注册表中的键。命令执行期间实例的登记可能更新或移除，两者各占一条。
// 进程名不能包含控制字符，因此不会与另一个进程的登记重名。
func shutdownCommandKey(name string) string { return name + "\tshutdown.command" }

// RecordShutdownCommand 登记正在执行的 shutdown.command。
//
// 控制器在命令结束之前被强制终止时，命令会继续运行，并可能把关闭请求发给随后启动的新实例。
// 登记之后，下一次清理能认出并先终止它（见 ProcessCleaner.terminateShutdownCommands）。
func (r *PidRegistry) RecordShutdownCommand(name string, pid int) {
	if r == nil {
		return
	}
	createTime := processCreateTime(pid)
	if createTime == 0 {
		return // 已经结束
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.records[shutdownCommandKey(name)] = PidRecord{
		Name: name, Pid: pid, StartedAt: time.Now(), CreateTime: createTime, ControllerInstance: r.instanceID, ShutdownCommand: true,
	}
	r.saveLocked()
}

// RemoveShutdownCommand 在 shutdown.command 结束后移除它的登记。
func (r *PidRegistry) RemoveShutdownCommand(name string, pid int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec, ok := r.records[shutdownCommandKey(name)]; ok && rec.Pid == pid {
		delete(r.records, shutdownCommandKey(name))
		r.saveLocked()
	}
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

// Survivors 返回登记的进程中身份已确认、仍在运行的那些，形如 "web(PID 123)"，按名称排序。
// 没有登记创建时间的旧格式记录无法确认身份，不计入。
func (r *PidRegistry) Survivors() []string {
	var survivors []string
	for _, rec := range r.All() {
		label := rec.Name
		if rec.ShutdownCommand {
			label += " 的 shutdown.command"
		}
		for _, pid := range rec.alivePids() {
			survivors = append(survivors, fmt.Sprintf("%s(PID %d)", label, pid))
		}
	}
	sort.Strings(survivors)
	return survivors
}

// alivePids 返回该记录登记的进程中身份已确认、仍在运行的 PID。
func (r PidRecord) alivePids() []int {
	var pids []int
	for _, identity := range append([]ProcessIdentity{{Pid: r.Pid, CreateTime: r.CreateTime}}, r.Leftovers...) {
		if identity.Pid <= 0 || identity.CreateTime <= 0 {
			continue
		}
		if (treeMember{pid: identity.Pid, createTime: identity.CreateTime}).alive() {
			pids = append(pids, identity.Pid)
		}
	}
	return pids
}

// saveLocked 原子写入注册表文件（调用者需持有锁）。
func (r *PidRegistry) saveLocked() {
	data, err := json.MarshalIndent(r.records, "", "  ")
	if err != nil {
		slog.Warn("序列化 PID 注册表失败", "err", err)
		return
	}
	if err := atomicfile.Write(r.path, data); err != nil {
		slog.Warn("更新 PID 注册表失败", "path", r.path, "err", err)
	}
}
