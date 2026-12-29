//go:build windows

package rollfile

import (
	"os"
	"path/filepath"
	"testing"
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
