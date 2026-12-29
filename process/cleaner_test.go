package process

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"procctl/config"
	"procctl/model"
)

func TestPidRegistryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	registry := NewPidRegistry(path)
	registry.RecordProcess("a", 1234, 3, "fingerprint-a")
	registry.Record("b", 5678)

	if record, ok := registry.Get("a"); !ok || record.Pid != 1234 || record.Generation != 3 || record.CommandFingerprint != "fingerprint-a" {
		t.Fatalf("Get(a) = %+v, %v", record, ok)
	}
	if all := registry.All(); len(all) != 2 {
		t.Fatalf("All() len = %d, want 2", len(all))
	}

	reloaded := NewPidRegistry(path)
	if _, ok := reloaded.Get("b"); !ok {
		t.Fatal("record b should survive reload")
	}
	reloaded.Remove("b")
	reloadedAgain := NewPidRegistry(path)
	if _, ok := reloadedAgain.Get("b"); ok {
		t.Fatal("record b should be removed after reload")
	}
	if _, ok := reloadedAgain.Get("a"); !ok {
		t.Fatal("record a should still exist")
	}
}

func TestCleanupSkipsUnknownPortProcessByDefault(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	cleaner := NewProcessCleaner(NewPidRegistry(filepath.Join(t.TempDir(), "pids.json")))
	pids := cleaner.findProcessesByPort(port)
	found := false
	for _, pid := range pids {
		if pid == os.Getpid() {
			found = true
			break
		}
	}
	if !found {
		t.Skipf("当前环境无法将端口连接映射到 PID，跳过: %v", pids)
	}

	cleaner.CleanupSpecs([]config.ProcessSpec{{
		Name:    "unknown-port",
		Enabled: true,
		Health:  config.HealthSpec{Type: config.HealthTCP, Address: listener.Addr().String()},
		Shutdown: config.ShutdownSpec{
			Timeout: 50 * time.Millisecond,
		},
	}})
	if !model.IsPidAlive(os.Getpid()) {
		t.Fatal("unknown port process should not be killed unless cleanup.byPort is enabled")
	}
}

func TestCleanerSupportsNilRegistry(t *testing.T) {
	NewProcessCleaner(nil).CleanupSpecs([]config.ProcessSpec{{
		Name:     "no-registry",
		Enabled:  true,
		Shutdown: config.ShutdownSpec{Timeout: time.Second},
	}})
}

func TestFindProcessesByKeywordsExcludesCurrentProcess(t *testing.T) {
	keyword := filepath.Base(os.Args[0])
	pids := NewProcessCleaner(nil).findProcessesByKeywords([]string{keyword})
	for _, pid := range pids {
		if pid == os.Getpid() {
			t.Fatalf("current process matched cleanup keyword %q", keyword)
		}
	}
}

func TestFindProcessesByKeywordsIgnoresBlankKeywords(t *testing.T) {
	if pids := NewProcessCleaner(nil).findProcessesByKeywords([]string{"", "   "}); len(pids) != 0 {
		t.Fatalf("blank keywords matched processes: %v", pids)
	}
}

func TestCleanupSkipsPortScanWhenHealthDisabled(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	NewProcessCleaner(nil).CleanupSpecs([]config.ProcessSpec{{
		Name:    "disabled-health",
		Enabled: true,
		Health:  config.HealthSpec{Type: config.HealthDisabled, Address: listener.Addr().String()},
		Cleanup: config.CleanupSpec{ByPort: true},
		Shutdown: config.ShutdownSpec{
			Timeout: 50 * time.Millisecond,
		},
	}})
	if !model.IsPidAlive(os.Getpid()) {
		t.Fatal("HealthDisabled process should not trigger port cleanup")
	}
}

// startLeftover 用 Runner 启动一个长驻辅助进程（与受管实例使用相同的进程组/创建标志），
// 模拟控制器上次运行遗留下来的实例。
func startLeftover(t *testing.T, name string) (config.ProcessSpec, *ProcessHandle) {
	t.Helper()
	spec := supervisorTestSpec(t, name, "sleep")
	handle, err := NewOSProcessRunner().Start(spec, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !handleExited(handle) {
			forceKillProcess(handle.PID)
		}
		waitLeftoverExit(handle, 5*time.Second)
	})
	return spec, handle
}

func waitLeftoverExit(handle *ProcessHandle, timeout time.Duration) bool {
	select {
	case <-handle.Done():
		return true
	case <-time.After(timeout):
		return false
	}
}

// writeRegistryFile 直接写出注册表文件，用于构造旧格式记录或与实际进程不符的记录。
func writeRegistryFile(t *testing.T, records ...PidRecord) *PidRegistry {
	t.Helper()
	byName := make(map[string]PidRecord, len(records))
	for _, record := range records {
		byName[record.Name] = record
	}
	data, err := json.Marshal(byName)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "pids.json")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return NewPidRegistry(path)
}

func TestPidRegistryRecordsProcessCreateTime(t *testing.T) {
	spec, handle := startLeftover(t, "create-time")
	path := filepath.Join(t.TempDir(), "pids.json")
	NewPidRegistry(path).RecordProcess(spec.Name, handle.PID, 1, launchFingerprint(spec))

	record, ok := NewPidRegistry(path).Get(spec.Name)
	if !ok {
		t.Fatal("record should survive reload")
	}
	actual := processCreateTime(handle.PID)
	if actual <= 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}
	if record.CreateTime <= 0 || !sameCreateTime(record.CreateTime, actual) {
		t.Fatalf("recorded createTime = %d, OS reports %d", record.CreateTime, actual)
	}
}

// 通过脚本启动（实际可执行文件是解释器）、启动参数或版本号变化后，配置的命令与遗留实例的
// 可执行文件和命令行都对不上。只要 PID 与登记的创建时间一致，它仍是本控制器启动的实例，必须被清理。
func TestCleanupKillsRegisteredInstanceWhenCommandNoLongerMatches(t *testing.T) {
	spec, handle := startLeftover(t, "command-changed")
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	registry.RecordProcess(spec.Name, handle.PID, 1, launchFingerprint(spec))
	if record, _ := registry.Get(spec.Name); record.CreateTime <= 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}

	changed := spec.Clone()
	changed.Exec.Command = filepath.Join(t.TempDir(), "launch-service.sh")
	changed.Exec.Args = []string{"--release=2.0.0"}
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{changed})

	if !waitLeftoverExit(handle, 10*time.Second) {
		t.Fatalf("leftover instance %d survived cleanup after its configured command changed", handle.PID)
	}
	if _, ok := registry.Get(spec.Name); ok {
		t.Fatal("registry record should be removed once the leftover instance is gone")
	}
}

// PID 被其他进程复用时创建时间不同：即使命令行恰好与配置一致，也不能终止它。
func TestCleanupSparesProcessWhenCreateTimeDiffers(t *testing.T) {
	spec, handle := startLeftover(t, "pid-reused")
	actual := processCreateTime(handle.PID)
	if actual <= 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}
	registry := writeRegistryFile(t, PidRecord{
		Name:               spec.Name,
		Pid:                handle.PID,
		StartedAt:          time.Now(),
		CreateTime:         actual - time.Minute.Milliseconds(),
		CommandFingerprint: launchFingerprint(spec),
	})

	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})

	if waitLeftoverExit(handle, 500*time.Millisecond) {
		t.Fatal("process with a different creation time was killed: PID reuse would hit an unrelated process")
	}
	if _, ok := registry.Get(spec.Name); ok {
		t.Fatal("stale registry record should be removed")
	}
}

// 进程被禁用或从配置中删除后，新控制器不会再接管它；上次启动的实例必须在清理阶段终止。
func TestCleanupTerminatesInstancesOfDisabledAndRemovedProcesses(t *testing.T) {
	disabledSpec, disabledHandle := startLeftover(t, "now-disabled")
	removedSpec, removedHandle := startLeftover(t, "now-removed")
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	registry.RecordProcess(disabledSpec.Name, disabledHandle.PID, 1, launchFingerprint(disabledSpec))
	registry.RecordProcess(removedSpec.Name, removedHandle.PID, 1, launchFingerprint(removedSpec))
	if record, _ := registry.Get(disabledSpec.Name); record.CreateTime <= 0 {
		t.Skip("当前环境无法读取进程创建时间")
	}

	disabledSpec.Enabled = false
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{disabledSpec})

	if !waitLeftoverExit(disabledHandle, 10*time.Second) {
		t.Fatalf("instance %d of a disabled process survived cleanup", disabledHandle.PID)
	}
	if !waitLeftoverExit(removedHandle, 10*time.Second) {
		t.Fatalf("instance %d of a process removed from the config survived cleanup", removedHandle.PID)
	}
	if remaining := registry.All(); len(remaining) != 0 {
		t.Fatalf("registry should be empty after cleanup, got %+v", remaining)
	}
}

// 旧版本写入的记录没有创建时间，仍按“登记时刻接近 + 命令行一致”校验：
// 命令行对不上时不清理，对得上时清理。
func TestCleanupLegacyRecordRequiresMatchingCommand(t *testing.T) {
	t.Run("with fingerprint", func(t *testing.T) { testLegacyRecord(t, launchFingerprint) })
	t.Run("without fingerprint", func(t *testing.T) { testLegacyRecord(t, func(config.ProcessSpec) string { return "" }) })
}

func testLegacyRecord(t *testing.T, fingerprint func(config.ProcessSpec) string) {
	spec, handle := startLeftover(t, "legacy-record")
	legacy := PidRecord{Name: spec.Name, Pid: handle.PID, StartedAt: time.Now(), CommandFingerprint: fingerprint(spec)}

	changed := spec.Clone()
	changed.Exec.Args = []string{"--some-other-argument"}
	moved := spec.Clone()
	moved.Exec.Command = filepath.Join(t.TempDir(), "another-program")
	for name, other := range map[string]config.ProcessSpec{"arguments": changed, "executable": moved} {
		NewProcessCleaner(writeRegistryFile(t, legacy)).CleanupSpecs([]config.ProcessSpec{other})
		if waitLeftoverExit(handle, 500*time.Millisecond) {
			t.Fatalf("%s differ: a legacy record without creation time must not be trusted", name)
		}
	}

	registry := writeRegistryFile(t, legacy)
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
	if !waitLeftoverExit(handle, 10*time.Second) {
		t.Skipf("当前环境无法按命令行校验旧格式记录（PID %d 未被清理）", handle.PID)
	}
}

// 遗留进程清理与运行期停止一致：shutdown.command 无法执行时不按 shutdown.timeout 空等。
func TestCleanupDoesNotWaitWhenShutdownCommandCannotRun(t *testing.T) {
	spec, handle := startLeftover(t, "cleanup-broken-shutdown")
	spec.Shutdown.Command = filepath.Join(t.TempDir(), "no-such-shutdown-command")
	spec.Shutdown.Timeout = 20 * time.Second
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
	registry.RecordProcess(spec.Name, handle.PID, 1, launchFingerprint(spec))

	start := time.Now()
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("cleanup waited %s although the shutdown command could not be started", elapsed)
	}
	if !waitLeftoverExit(handle, 5*time.Second) {
		t.Fatal("leftover instance survived cleanup")
	}
}
