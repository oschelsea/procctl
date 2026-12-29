//go:build windows

package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// openExclusive 以不允许删除、改名的共享方式打开文件，与大多数读取文件的 Windows 程序相同。
func openExclusive(t *testing.T, path string) windows.Handle {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return handle
}

// 替换时恰好有程序在读取目标文件：读取结束后替换必须生效，否则磁盘上的内容停留在旧状态。
func TestWriteSurvivesTransientReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := Write(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	handle := openExclusive(t, path)
	if err := os.Rename(path, path+".moved"); err == nil {
		t.Fatal("test setup: the open handle should block renaming")
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(60 * time.Millisecond)
		_ = windows.CloseHandle(handle)
	}()
	err := Write(path, []byte("new"))
	<-released
	if err != nil {
		t.Fatal(err)
	}
	requireContent(t, path, "new")
}

// 一直被占用时放弃并报错，原内容不受影响，也不会无限期阻塞调用方。
func TestWriteGivesUpOnPermanentReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := Write(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	handle := openExclusive(t, path)
	started := time.Now()
	err := Write(path, []byte("new"))
	elapsed := time.Since(started)
	_ = windows.CloseHandle(handle)
	if err == nil {
		t.Fatal("replacing an occupied file succeeded")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("gave up only after %s", elapsed)
	}
	requireContent(t, path, "old")
	requireNoTemporaryFile(t, path)
}
