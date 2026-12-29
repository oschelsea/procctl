package process

import (
	"fmt"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"procctl/config"
)

func emptyRegistry(t *testing.T) *PidRegistry {
	t.Helper()
	return NewPidRegistry(filepath.Join(t.TempDir(), "pids.json"))
}

// cleanup.byPort 由用户显式开启后，监听健康检查端口的进程按遗留进程终止；默认只警告。
func TestCleanupByPort(t *testing.T) {
	_, handle, address := startListener(t)
	spec := fakeSpec("by-port")
	spec.Health = config.HealthSpec{Type: config.HealthTCP, Address: address}
	cleaner := NewProcessCleaner(emptyRegistry(t))
	cleaner.CleanupSpecs([]config.ProcessSpec{spec})
	if waitLeftoverExit(handle, 300*time.Millisecond) {
		t.Fatal("listener was killed although cleanup.byPort is off")
	}
	spec.Cleanup.ByPort = true
	disabled := spec
	disabled.Enabled = false
	cleaner.CleanupSpecs([]config.ProcessSpec{disabled})
	if waitLeftoverExit(handle, 300*time.Millisecond) {
		t.Fatal("a disabled process must not clean up by port")
	}
	cleaner.CleanupSpecs([]config.ProcessSpec{spec})
	if !waitLeftoverExit(handle, 5*time.Second) {
		t.Fatal("listener survived cleanup.byPort")
	}
}

// 关键字须全部出现在命令行中才匹配，只终止匹配到的进程。
func TestCleanupByKeywords(t *testing.T) {
	exe := copyHelperExe(t)
	marker := fmt.Sprintf("procctl-test-marker-%d", time.Now().UnixNano())
	target, bystander := startMarkedHelper(t, exe, marker+"-target"), startMarkedHelper(t, exe, marker+"-other")
	spec := fakeSpec("by-keyword")
	spec.Cleanup.CommandLineKeywords = []string{marker, "-target"}
	NewProcessCleaner(emptyRegistry(t)).CleanupSpecs([]config.ProcessSpec{spec})
	if !waitLeftoverExit(target, 5*time.Second) {
		t.Error("matching process survived")
	}
	if waitLeftoverExit(bystander, 300*time.Millisecond) {
		t.Error("process matching only one keyword was killed")
	}
}

// 遗留进程优先用 shutdown.command 关闭，进程一退出就结束等待，不耗完 shutdown.timeout。
func TestCleanupUsesShutdownCommand(t *testing.T) {
	spec, handle, _ := startListener(t)
	registry := emptyRegistry(t)
	registry.RecordProcess(spec.Name, handle.PID, 1, launchFingerprint(spec))
	spec.Shutdown = config.ShutdownSpec{
		Command: spec.Exec.Command, Args: []string{"-test.run=^TestIOHelperProcess$", "--", "stop-pid", strconv.Itoa(handle.PID)}, Timeout: 20 * time.Second,
	}
	begin := time.Now()
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{spec})
	if elapsed := time.Since(begin); elapsed > 10*time.Second {
		t.Errorf("cleanup took %s", elapsed)
	}
	if !waitLeftoverExit(handle, time.Second) {
		t.Fatal("leftover survived")
	}
	if record, ok := registry.Get(spec.Name); ok {
		t.Errorf("record survived: %+v", record)
	}
}

// 记录中的进程早已退出：清理只移除记录。
func TestCleanupDropsStaleRecords(t *testing.T) {
	registry := writeRegistryFile(t,
		PidRecord{Name: "gone", Pid: nonexistentPID, CreateTime: 1}, PidRecord{Name: "removed", Pid: nonexistentPID, CreateTime: 1},
		PidRecord{Name: "invalid", Pid: -5}, PidRecord{Name: "children", Leftovers: []ProcessIdentity{{Pid: nonexistentPID, CreateTime: 1}, {Pid: 0, CreateTime: 1}}})
	NewProcessCleaner(registry).CleanupSpecs([]config.ProcessSpec{fakeSpec("gone"), fakeSpec("invalid"), fakeSpec("children")})
	if records := registry.All(); len(records) != 0 {
		t.Fatalf("records = %+v", records)
	}
}

// 没有创建时间的旧格式记录：配置中已无该进程、或登记时刻与进程创建时间相差太远时，不能终止。
func TestCleanupSparesUnverifiableLegacyRecords(t *testing.T) {
	spec, handle := startLeftover(t, "legacy")
	fingerprint := launchFingerprint(spec)
	for name, tc := range map[string]struct {
		record PidRecord
		specs  []config.ProcessSpec
	}{
		"removed from config": {PidRecord{Name: "legacy", Pid: handle.PID, StartedAt: time.Now(), CommandFingerprint: fingerprint}, nil},
		"recorded long ago":   {PidRecord{Name: "legacy", Pid: handle.PID, StartedAt: time.Now().Add(-time.Hour), CommandFingerprint: fingerprint}, []config.ProcessSpec{spec}},
		"other fingerprint":   {PidRecord{Name: "legacy", Pid: handle.PID, StartedAt: time.Now(), CommandFingerprint: "different"}, []config.ProcessSpec{spec}},
	} {
		NewProcessCleaner(writeRegistryFile(t, tc.record)).CleanupSpecs(tc.specs)
		if waitLeftoverExit(handle, 200*time.Millisecond) {
			t.Fatalf("%s: process was killed", name)
		}
	}
}

func TestSameCreateTimeAndExecutable(t *testing.T) {
	if !sameCreateTime(1000, 1000) || sameCreateTime(1000, 9000) || sameCreateTime(9000, 1000) {
		t.Error("sameCreateTime")
	}
	exe := helperExe(t)
	if !sameProcessExecutable(exe, exe) || sameProcessExecutable(exe, exe+"x") {
		t.Error("sameProcessExecutable")
	}
	if got := normalizeCommandArg(` "a b" `); got != "a b" {
		t.Errorf("normalizeCommandArg = %q", got)
	}
}
