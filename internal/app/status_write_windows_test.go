//go:build windows

package app

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// 退出时恰好有监控程序在读取 status.json：最终状态仍要落盘，否则文件会一直显示控制器在运行。
func TestFinalStatusSurvivesTransientReader(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, StatusFileName)
	writer := NewStatusWriter(newAppTestController(t, appTestSpec("api", "")), path, "processes.yml")
	writer.Start()
	for deadline := time.Now().Add(10 * time.Second); ReadControllerStatus(dir) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("status.json was not written")
		}
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(80*time.Millisecond, func() { _ = windows.CloseHandle(reader) })
	writer.WriteFinal()
	if status := ReadControllerStatus(dir); status == nil || status.State != "STOPPED" {
		t.Errorf("status after exit = %+v", status)
	}
}
