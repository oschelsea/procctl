package process

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// time.Time 是结构体，omitempty 对它不起作用：从未启动过的进程也会输出
// "startedAt":"0001-01-01T00:00:00Z" 这样的占位值。零值时间必须从状态 JSON 中省略。
func TestProcessSnapshotOmitsZeroTimes(t *testing.T) {
	data, err := json.Marshal(ProcessSnapshot{Name: "never-started"})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"startedAt", "nextRestartAt"} {
		if strings.Contains(string(data), field) {
			t.Fatalf("zero time leaked into snapshot JSON (%s): %s", field, data)
		}
	}

	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	data, err = json.Marshal(ProcessSnapshot{Name: "running", StartedAt: started, NextRestartAt: started.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	var decoded ProcessSnapshot
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.StartedAt.Equal(started) || !decoded.NextRestartAt.Equal(started.Add(time.Minute)) {
		t.Fatalf("non-zero times did not survive a round trip: %s", data)
	}
}
