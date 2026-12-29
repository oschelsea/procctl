package process

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"procctl/config"
)

// 注册表损坏不能妨碍控制器启动：按空表重建，并可继续登记。
func TestRegistryRebuildsDamagedFile(t *testing.T) {
	for name, content := range map[string]string{
		"missing": "", "empty": " ", "truncated": `{"api":{"pid":`, "wrong type": `[1,2]`, "wrong field type": `{"api":{"pid":"x"}}`, "binary": "\x00\x01",
	} {
		path := filepath.Join(t.TempDir(), "pids.json")
		if name != "missing" {
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}
		registry := NewPidRegistry(path)
		if records := registry.All(); len(records) != 0 {
			t.Errorf("%s: records = %+v", name, records)
		}
		registry.Record("api", os.Getpid())
		if record, ok := NewPidRegistry(path).Get("api"); !ok || record.Pid != os.Getpid() || record.Name != "api" {
			t.Errorf("%s: record after rebuild = %+v, %v", name, record, ok)
		}
	}
}

func TestNilRegistryIsUsable(t *testing.T) {
	var registry *PidRegistry
	registry.Record("api", 1)
	registry.RecordLeftovers("api", nil)
	registry.Remove("api")
	if _, ok := registry.Get("api"); ok || registry.All() != nil {
		t.Fatal("nil registry returned records")
	}
}

// 残留子进程的登记替换主进程的登记；无法确认身份的成员不登记，一个都不剩时移除整条记录。
func TestRecordLeftoversKeepsOnlyIdentifiableMembers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	registry := NewPidRegistry(path)
	registry.RecordProcess("api", os.Getpid(), 4, "fingerprint")
	registry.RecordLeftovers("api", []treeMember{{pid: 0, createTime: 5}, {pid: 12, createTime: 0}, {pid: 13, createTime: 99}})
	record, ok := NewPidRegistry(path).Get("api")
	if !ok || record.Pid != 0 || len(record.Leftovers) != 1 || record.Leftovers[0] != (ProcessIdentity{Pid: 13, CreateTime: 99}) {
		t.Fatalf("record = %+v, %v", record, ok)
	}
	registry.RecordLeftovers("api", []treeMember{{pid: 12}})
	if records := NewPidRegistry(path).All(); len(records) != 0 {
		t.Fatalf("records = %+v, want none", records)
	}
}

func TestRegistryRemoveIsPersistent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	registry := NewPidRegistry(path)
	registry.Record("a", 1)
	registry.Record("b", 2)
	registry.Remove("a")
	registry.Remove("missing")
	reloaded := NewPidRegistry(path)
	if _, ok := reloaded.Get("a"); ok || len(reloaded.All()) != 1 {
		t.Fatalf("records = %+v", reloaded.All())
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	registry := NewPidRegistry(path)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			for n := 0; n < 5; n++ {
				registry.RecordProcess(name, 0, uint64(n), "")
				registry.All()
				if n < 4 {
					registry.Remove(name)
				}
			}
		}(fmt.Sprintf("p%d", i))
	}
	wg.Wait()
	if got := len(NewPidRegistry(path).All()); got != 8 {
		t.Fatalf("persisted %d records, want 8", got)
	}
}

// 数据目录不可写时登记只留在内存中，不能影响进程管理。
func TestRegistrySurvivesUnwritablePath(t *testing.T) {
	registry := NewPidRegistry(filepath.Join(t.TempDir(), "missing", "pids.json"))
	registry.Record("api", os.Getpid())
	if _, ok := registry.Get("api"); !ok {
		t.Fatal("in-memory record is missing")
	}
}

// 指纹要区分参数边界、工作目录与命令，否则改过命令的进程会被当成同一个。
func TestLaunchFingerprint(t *testing.T) {
	base := config.ProcessSpec{Name: "api", Exec: config.ExecSpec{Command: "server", Args: []string{"a", "b"}, WorkingDir: "/srv"}}
	same := base.Clone()
	same.Restart.MaxAttempts = 9
	if launchFingerprint(base) != launchFingerprint(same) {
		t.Error("fingerprint depends on settings unrelated to the launch")
	}
	for name, change := range map[string]func(*config.ExecSpec){
		"joined args": func(e *config.ExecSpec) { e.Args = []string{"ab"} },
		"order":       func(e *config.ExecSpec) { e.Args = []string{"b", "a"} },
		"extra empty": func(e *config.ExecSpec) { e.Args = []string{"a", "b", ""} },
		"command":     func(e *config.ExecSpec) { e.Command = "server2" },
		"working dir": func(e *config.ExecSpec) { e.WorkingDir = "/srv2" },
	} {
		changed := base.Clone()
		change(&changed.Exec)
		if launchFingerprint(base) == launchFingerprint(changed) {
			t.Errorf("%s: fingerprint did not change", name)
		}
	}
}

func TestProcessCreateTime(t *testing.T) {
	if processCreateTime(os.Getpid()) <= 0 {
		t.Error("own creation time is unavailable")
	}
	for _, pid := range []int{0, -1, nonexistentPID} {
		if got := processCreateTime(pid); got != 0 {
			t.Errorf("processCreateTime(%d) = %d", pid, got)
		}
	}
	if a, b := newInstanceID(), newInstanceID(); a == b || len(a) != 32 {
		t.Errorf("instance ids %q, %q", a, b)
	}
}

// Survivors 只报告身份确认仍在运行的登记进程：stop 据此判断控制器退出后是否还有遗留。
func TestRegistrySurvivors(t *testing.T) {
	_, web := startLeftover(t, "web")
	_, worker := startLeftover(t, "worker")
	registry := emptyRegistry(t)
	registry.Record("web", web.PID)
	registry.RecordLeftovers("app", []treeMember{newTreeMember(worker.PID)})
	registry.Record("gone", nonexistentPID)
	reused := newTreeMember(web.PID)
	reused.createTime -= 60_000
	registry.RecordLeftovers("reused", []treeMember{reused})
	want := []string{fmt.Sprintf("app(PID %d)", worker.PID), fmt.Sprintf("web(PID %d)", web.PID)}
	// 从文件重新读取，与命令行进程的用法一致。
	if got := NewPidRegistry(registry.path).Survivors(); !slices.Equal(got, want) {
		t.Errorf("survivors = %q, want %q", got, want)
	}
	forceKillProcess(web.PID)
	if !waitLeftoverExit(web, waitLimit) {
		t.Fatal("helper did not exit")
	}
	if got := registry.Survivors(); !slices.Equal(got, want[:1]) {
		t.Errorf("survivors after web exited = %q, want %q", got, want[:1])
	}
	var missing *PidRegistry
	if got := missing.Survivors(); got != nil {
		t.Errorf("nil registry = %q", got)
	}
}
