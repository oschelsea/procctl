package process

import (
	"os"
	"testing"
)

// 命令名可以包含空格和括号，字段位置必须从最后一个右括号之后数起。
func TestParseStartTicks(t *testing.T) {
	const tail = " S 1 100 100 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 1 0 987654 1000 200"
	for stat, want := range map[string]uint64{
		"42 (web)" + tail:              987654,
		"42 (a b) c (d) 1 2 3)" + tail: 987654,
		"42 ())" + tail + "\n":         987654,
	} {
		if got, ok := parseStartTicks(stat); !ok || got != want {
			t.Errorf("parseStartTicks(%q) = %d, %v", stat, got, ok)
		}
	}
	for _, stat := range []string{"", "42 web S 1", "42 (web)", "42 (web) S 1 2 3", "42 (web) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 0 0 1 0 x 1"} {
		if got, ok := parseStartTicks(stat); ok {
			t.Errorf("parseStartTicks(%q) = %d, want failure", stat, got)
		}
	}
}

func TestBootIdentity(t *testing.T) {
	first, later := bootIdentity("boot-a", 100), bootIdentity("boot-a", 101)
	if first != bootIdentity("boot-a", 100) {
		t.Error("the identity must be stable")
	}
	if first <= 0 || first >= later {
		t.Errorf("identities of one boot must be positive and ordered: %d %d", first, later)
	}
	if first == bootIdentity("boot-b", 100) {
		t.Error("the same tick of another boot is another process")
	}
	const millis = int64(1893456000000) // 2030 年
	if !isBootIdentity(first) || isBootIdentity(millis) || isBootIdentity(0) {
		t.Error("isBootIdentity cannot tell the representations apart")
	}
	// 滴答数是精确值，不适用毫秒时间戳的容差。
	if !sameCreateTime(first, first) || sameCreateTime(first, later) || sameCreateTime(first, millis) {
		t.Error("sameCreateTime")
	}
}

// 登记的创建时间无论是哪种表示方式，都能与当前进程比较：早期版本在 Linux 上登记的是毫秒时间戳。
func TestCurrentCreateTimeMatchesRecordedForm(t *testing.T) {
	pid := os.Getpid()
	for name, recorded := range map[string]int64{"current": processCreateTime(pid), "wall clock": wallClockCreateTime(pid)} {
		if recorded <= 0 {
			t.Fatalf("%s: cannot read the create time", name)
		}
		if !sameCreateTime(recorded, currentCreateTime(pid, recorded)) || !(treeMember{pid: pid, createTime: recorded}).alive() {
			t.Errorf("%s: the current process is not recognized by %d", name, recorded)
		}
		if (treeMember{pid: pid, createTime: recorded - 60_000}).alive() {
			t.Errorf("%s: another create time was accepted", name)
		}
	}
	if (treeMember{pid: nonexistentPID, createTime: 1}).alive() || (treeMember{pid: nonexistentPID}).alive() {
		t.Error("a nonexistent process is reported as alive")
	}
}
