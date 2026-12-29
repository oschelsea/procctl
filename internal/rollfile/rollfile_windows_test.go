//go:build windows

package rollfile

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

const fullLayout = "out.1.log=1 out.2.log=2 out.3.log=3 out.log=c"

func fullSet(t *testing.T) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "out.log")
	write(t, path, "c")
	for index, content := range []string{"1", "2", "3"} {
		write(t, ArchiveName(path, index+1), content)
	}
	return dir, path
}

// 当前文件被其他程序占用时无法改名。调用方会反复重试，每次都不能动已有归档，否则历史会被逐个挤掉。
func TestRotateKeepsArchivesWhileCurrentFileIsInUse(t *testing.T) {
	dir, path := fullSet(t)
	viewer, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	for round := range 5 {
		if err := Rotate(path, 3); err == nil {
			t.Fatal("renaming a file that is in use should fail")
		}
		if got := layout(t, dir); got != fullLayout {
			t.Fatalf("round %d: %s, want %s", round, got, fullLayout)
		}
	}
	_ = viewer.Close()
	if err := Rotate(path, 3); err != nil {
		t.Fatal(err)
	}
	if got := layout(t, dir); got != "out.1.log=c out.2.log=1 out.3.log=2" {
		t.Errorf("after the viewer is closed: %s", got)
	}
}

// 某个归档被占用、无法后移时，损失至多是本来就该淘汰的最旧一个，重复重试不再扩大。
func TestRotateLosesNothingMoreWhileAnArchiveIsInUse(t *testing.T) {
	dir, path := fullSet(t)
	viewer, err := os.Open(ArchiveName(path, 1))
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	for round := range 5 {
		if err := Rotate(path, 3); err == nil {
			t.Fatal("shifting an archive that is in use should fail")
		}
		if got := layout(t, dir); got != "out.1.log=1 out.3.log=2 out.log=c" {
			t.Fatalf("round %d: %s", round, got)
		}
	}
	_ = viewer.Close()
	if err := Rotate(path, 3); err != nil {
		t.Fatal(err)
	}
	if got := layout(t, dir); got != "out.1.log=c out.2.log=1 out.3.log=2" {
		t.Errorf("after the viewer is closed: %s", got)
	}
}

// 最旧的归档本来就要淘汰：它是只读的，或正被允许删除的程序（如日志采集）读取，都不应使归档失败。
func TestRotateDiscardsProtectedOldestArchive(t *testing.T) {
	const want = "out.1.log=c out.2.log=1 out.3.log=2"
	t.Run("read-only", func(t *testing.T) {
		dir, path := fullSet(t)
		if err := os.Chmod(ArchiveName(path, 3), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := Rotate(path, 3); err != nil {
			t.Fatal(err)
		}
		if got := layout(t, dir); got != want {
			t.Errorf("layout = %s, want %s", got, want)
		}
	})
	t.Run("being read", func(t *testing.T) {
		dir, path := fullSet(t)
		name, err := windows.UTF16PtrFromString(ArchiveName(path, 3))
		if err != nil {
			t.Fatal(err)
		}
		reader, err := windows.CreateFile(name, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		err = Rotate(path, 3)
		_ = windows.CloseHandle(reader)
		if err != nil {
			t.Fatal(err)
		}
		if got := layout(t, dir); got != want {
			t.Errorf("layout = %s, want %s", got, want)
		}
	})
}
