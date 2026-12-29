//go:build windows

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 有人正开着日志查看时文件无法改名。控制器会隔一段时间重试滚动，每次失败都不能损失已有归档，
// 日志也要继续写进当前文件。
func TestLogArchivesSurviveWhileLogIsBeingViewed(t *testing.T) {
	dir := t.TempDir()
	active := filepath.Join(dir, "procctl.log")
	for index := 1; index <= 3; index++ {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("procctl.%d.log", index)), fmt.Sprint("archive ", index))
	}
	writeFile(t, active, "0123456789\n")
	viewer, err := os.Open(active)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()

	writer := newSizeRollingWriter(dir, "procctl", 10, 3)
	writer.warned = true
	defer writer.Close()
	want := "0123456789\n"
	for round := range 5 {
		line := fmt.Sprintf("line %d\n", round)
		if _, err := writer.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		want += line
		writer.rolloverRetryAt = time.Now().Add(-time.Second) // 到了下一次重试的时间
		for index := 1; index <= 3; index++ {
			if got := readFile(t, filepath.Join(dir, fmt.Sprintf("procctl.%d.log", index))); got != fmt.Sprint("archive ", index) {
				t.Fatalf("round %d: archive %d now holds %q", round, index, got)
			}
		}
	}
	if got := readFile(t, active); got != want {
		t.Fatalf("active log = %q, want %q", got, want)
	}
	_ = viewer.Close()
	if _, err := writer.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, active); got != "after\n" {
		t.Errorf("active log after the viewer is closed = %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "procctl.1.log")); got != want {
		t.Errorf("newest archive = %q, want %q", got, want)
	}
	if got := readFile(t, filepath.Join(dir, "procctl.3.log")); !strings.HasSuffix(got, "2") {
		t.Errorf("oldest archive = %q, want the former second one", got)
	}
}
