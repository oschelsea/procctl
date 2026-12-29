package rollfile

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// layout 返回目录内容，形如 "out.1.log=a out.log=b"；目录以 "/" 结尾。
func layout(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var items []string
	for _, entry := range entries {
		if entry.IsDir() {
			items = append(items, entry.Name()+"/")
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, entry.Name()+"="+string(data))
	}
	sort.Strings(items)
	return strings.Join(items, " ")
}

func TestArchiveName(t *testing.T) {
	for input, want := range map[string]string{
		"stdout.log": "stdout.2.log", "app.out.log": "app.out.2.log", "stdout": "stdout.2",
		filepath.Join("a.b", "out"): filepath.Join("a.b", "out.2"),
	} {
		if got := ArchiveName(input, 2); got != want {
			t.Errorf("ArchiveName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRotate(t *testing.T) {
	for name, tc := range map[string]struct {
		files      map[string]string
		maxBackups int
		want       string
	}{
		"first archive": {map[string]string{"out.log": "c"}, 3, "out.1.log=c"},
		"archives shift and the oldest is dropped": {
			map[string]string{"out.log": "c", "out.1.log": "1", "out.2.log": "2", "out.3.log": "3"}, 3,
			"out.1.log=c out.2.log=1 out.3.log=2"},
		"a gap absorbs the shift, nothing is dropped": {
			map[string]string{"out.log": "c", "out.1.log": "1", "out.3.log": "3"}, 3,
			"out.1.log=c out.2.log=1 out.3.log=3"},
		"archives beyond a reduced limit are removed": {
			map[string]string{"out.log": "c", "out.1.log": "1", "out.2.log": "2", "out.3.log": "3", "out.4.log": "4"}, 2,
			"out.1.log=c out.2.log=1"},
		"at least one archive is kept": {map[string]string{"out.log": "c", "out.1.log": "1"}, 0, "out.1.log=c"},
		"content left by an interrupted rotation is archived first": {
			map[string]string{"out.log": "c", "out.log.rotating": "p", "out.1.log": "1"}, 3,
			"out.1.log=c out.2.log=p out.3.log=1"},
		"unrelated files are untouched": {
			map[string]string{"out.log": "c", "out.old.log": "x", "other.1.log": "y"}, 2,
			"other.1.log=y out.1.log=c out.old.log=x"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for file, content := range tc.files {
				write(t, filepath.Join(dir, file), content)
			}
			if err := Rotate(filepath.Join(dir, "out.log"), tc.maxBackups); err != nil {
				t.Fatal(err)
			}
			if got := layout(t, dir); got != tc.want {
				t.Errorf("after rotation:\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestRotateMissingFile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "out.1.log"), "1")
	if err := Rotate(filepath.Join(dir, "out.log"), 3); !os.IsNotExist(err) {
		t.Fatalf("error = %v, want not exist", err)
	}
	if got := layout(t, dir); got != "out.1.log=1" {
		t.Errorf("existing archive was touched: %s", got)
	}
}

// 归档位置被占（这里用非空目录代替）时当前文件必须回到原位，重复失败也不丢任何归档；障碍消除后恢复正常。
func TestRotateRestoresCurrentFileOnFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "out.log")
	blocked := ArchiveName(path, 1)
	if err := os.MkdirAll(filepath.Join(blocked, "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, ArchiveName(path, 3), "3")
	// 第 2 个归档是非空目录，第 1 个无法移过去，也无法被覆盖。
	if err := os.MkdirAll(filepath.Join(ArchiveName(path, 2), "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	for round := range 3 {
		write(t, path, fmt.Sprint("c", round))
		if err := Rotate(path, 1); err == nil {
			t.Fatal("rotation should fail while the archive name is occupied")
		}
		if got, want := layout(t, dir), fmt.Sprintf("out.1.log/ out.2.log/ out.3.log=3 out.log=c%d", round); got != want {
			t.Fatalf("round %d:\n got %s\nwant %s", round, got, want)
		}
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(ArchiveName(path, 2)); err != nil {
		t.Fatal(err)
	}
	if err := Rotate(path, 3); err != nil {
		t.Fatal(err)
	}
	if got := layout(t, dir); got != "out.1.log=c2 out.3.log=3" {
		t.Errorf("after recovery: %s", got)
	}
}
