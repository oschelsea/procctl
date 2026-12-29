//go:build windows

package process

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// 写注册表时恰好有程序在读取它（杀毒扫描、监控采集）：磁盘上的记录不能停留在旧状态，
// 否则控制器崩溃后，漏记的进程不会被清理。
func TestRegistryPersistsDespiteTransientReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pids.json")
	registry := NewPidRegistry(path)
	registry.RecordProcess("first", nonexistentPID, 1, "a")
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(80*time.Millisecond, func() { _ = windows.CloseHandle(reader) })
	registry.RecordProcess("second", nonexistentPID, 1, "b")
	if records := NewPidRegistry(path).All(); len(records) != 2 {
		t.Errorf("records on disk = %+v, want both processes", records)
	}
}

// Windows 用以等号开头的变量（=C:=C:\dir）记录各盘的当前目录，传给子进程时不能互相覆盖。
func TestMergeEnvironmentKeepsDriveVariables(t *testing.T) {
	t.Setenv("=Q:", `Q:\work`)
	t.Setenv("=R:", `R:\data`)
	env := mergeEnvironment(map[string]string{"PLAIN": "1"})
	found := map[string]int{}
	for _, entry := range env {
		found[entry]++
	}
	if found[`=Q:=Q:\work`] != 1 || found[`=R:=R:\data`] != 1 || found["PLAIN=1"] != 1 {
		t.Errorf("environment lacks a drive variable or the override: %q", env)
	}
}
