package process

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"

	gopsprocess "github.com/shirou/gopsutil/v4/process"

	"procctl/config"
	"procctl/internal/atomicfile"
)

// PidRecord PID 注册表记录。
type PidRecord struct {
	Name      string    `json:"name"`
	Pid       int       `json:"pid"`
	StartedAt time.Time `json:"startedAt"`
	// CreateTime 登记时由操作系统报告的进程创建时间（毫秒时间戳），与 PID 一起构成进程身份：
	// PID 会被系统复用，而同一 PID 上创建时间也相同的只可能是当初登记的那个进程。
	// 0 表示登记时未能读取，或记录由不含该字段的旧版本写入。
	CreateTime         int64  `json:"createTime,omitempty"`
	Generation         uint64 `json:"generation,omitempty"`
	ControllerInstance string `json:"controllerInstance,omitempty"`
	CommandFingerprint string `json:"commandFingerprint,omitempty"`
	// Leftovers 实例主进程已经退出、但它启动的子进程仍在运行时，登记这些子进程的身份。
	// 此时 Pid 为 0。控制器在下次启动该进程之前终止它们；控制器自身先退出的，由下次启动清理处理。
	Leftovers []ProcessIdentity `json:"leftovers,omitempty"`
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

// processCreateTime 返回操作系统报告的进程创建时间（毫秒时间戳）；进程不存在或无法读取时返回 0。
func processCreateTime(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	proc, err := gopsprocess.NewProcess(int32(pid))
	if err != nil {
		return 0
	}
	createTime, err := proc.CreateTime()
	if err != nil || createTime <= 0 {
		return 0
	}
	return createTime
}

// sameCreateTime 判断登记的创建时间与当前读取到的是否属于同一个进程。
// Windows、macOS 等平台的创建时间在进程生命周期内固定不变，要求完全一致；
// Linux 的创建时间由“系统启动时刻 + 启动后的时钟滴答”换算，而启动时刻是按当前系统时钟
// 反推并取整到秒的，同一个进程前后两次读取可能相差 1 秒，因此保留 2 秒容差。
func sameCreateTime(recorded, actual int64) bool {
	delta := recorded - actual
	if delta < 0 {
		delta = -delta
	}
	if runtime.GOOS == "linux" {
		return delta <= 2000
	}
	return delta == 0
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
		for _, identity := range append([]ProcessIdentity{{Pid: rec.Pid, CreateTime: rec.CreateTime}}, rec.Leftovers...) {
			if identity.Pid <= 0 || identity.CreateTime <= 0 {
				continue
			}
			if (treeMember{pid: identity.Pid, createTime: identity.CreateTime}).alive() {
				survivors = append(survivors, fmt.Sprintf("%s(PID %d)", rec.Name, identity.Pid))
			}
		}
	}
	sort.Strings(survivors)
	return survivors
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
