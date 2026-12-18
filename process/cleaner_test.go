package process

import (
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
