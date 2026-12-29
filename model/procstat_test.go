package model

import (
	"os"
	"strings"
	"testing"
)

func TestStatShowsExited(t *testing.T) {
	stat := func(name, state, threads string) string {
		return "42 (" + name + ") " + state + " 1 100 100 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 " + threads + " 0 987654 1000 200\n"
	}
	for content, want := range map[string]bool{
		stat("web", "Z", "1"):       true,
		stat("web", "X", "0"):       true,
		stat("a) Z (b", "Z", "1"):   true,
		stat("a) Z (b", "S", "1"):   false, // 命令名里的内容不是状态
		stat("web", "R", "1"):       false,
		stat("web", "S", "12"):      false,
		stat("web", "D", "1"):       false,
		stat("web", "T", "1"):       false,
		stat("web", "Z", "3"):       false, // 主线程已结束，其他线程仍在运行
		stat("web", "Z", "x"):       false,
		"":                          false,
		"42 web Z 1":                false,
		"42 (web)":                  false,
		"42 (web) Z 1 100 100 0 -1": false,
	} {
		if got := statShowsExited(content); got != want {
			t.Errorf("statShowsExited(%q) = %v, want %v", strings.TrimSpace(content), got, want)
		}
	}
}

func TestIsZombieIsFalseForRunningProcess(t *testing.T) {
	if IsZombie(os.Getpid()) || IsZombie(0) || IsZombie(-1) {
		t.Error("a running or nonexistent process was reported as a zombie")
	}
}
