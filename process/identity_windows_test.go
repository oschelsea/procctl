package process

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCreateTimeWithoutAccess(t *testing.T) {
	pid := os.Getpid()
	if got, want := createTimeWithoutAccess(pid), CreateTimeMillis(pid); got != want || got == 0 {
		t.Errorf("system table reports %d, the process itself %d", got, want)
	}
	if got := createTimeWithoutAccess(1); got != 0 { // Windows 的 PID 都是 4 的倍数
		t.Errorf("create time of a missing process = %d", got)
	}
	if CreateTimeMillis(0) != 0 || CreateTimeMillis(-1) != 0 {
		t.Error("invalid PIDs must not have a create time")
	}
	const system = 4 // 普通用户打不开 System 进程
	if CreateTimeMillis(system) == 0 {
		t.Error("the create time of a process that cannot be opened was not read")
	}
}

// denyAccess 使当前用户打不开 pid，相当于它由另一个用户启动。已经持有的句柄不受影响。
func denyAccess(t *testing.T, pid int) {
	t.Helper()
	handle, err := windows.OpenProcess(windows.WRITE_DAC, false, uint32(pid))
	requireNoError(t, err)
	defer windows.CloseHandle(handle)
	descriptor, err := windows.SecurityDescriptorFromString("D:P")
	requireNoError(t, err)
	acl, _, err := descriptor.DACL()
	requireNoError(t, err)
	requireNoError(t, windows.SetSecurityInfo(handle, windows.SE_KERNEL_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
	if probe, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)); err == nil {
		_ = windows.CloseHandle(probe)
		t.Skip("当前用户不受进程访问控制的限制")
	}
}

// 遗留进程由其他用户或以更高的权限启动，当前用户打不开它：不能当它已经退出而移除登记、报告清理成功，
// 否则有权限的用户之后也认不出它了。
func TestCleanupKeepsRecordOfInaccessibleInstance(t *testing.T) {
	handle := startIO(t, supervisorTestSpec(t, "web", "sleep"))
	path := filepath.Join(t.TempDir(), "pids.json")
	NewPidRegistry(path).Record("web", handle.PID)
	t.Cleanup(func() { _ = handle.cmd.Process.Kill() }) // 之后只有启动时得到的句柄还能终止它
	denyAccess(t, handle.PID)

	registry := NewPidRegistry(path)
	NewProcessCleaner(registry).CleanupSpecs(nil)
	if handleExited(handle) {
		t.Fatal("the instance was terminated although it cannot be opened")
	}
	if survivors := NewPidRegistry(path).Survivors(); len(survivors) != 1 || !strings.HasPrefix(survivors[0], "web(PID ") {
		t.Errorf("survivors = %v", survivors)
	}
}
