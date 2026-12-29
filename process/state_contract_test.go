package process

import (
	"encoding/json"
	"testing"
	"time"
)

// 就绪 = RUNNING 且（未配置健康检查或健康检查通过）。
func TestSnapshotReadyMatrix(t *testing.T) {
	phases := []Phase{PhaseStopped, PhaseWaitingDependency, PhaseStarting, PhaseRunning, PhaseStopping, PhaseStopFailed, PhaseBackoff, PhaseFailed}
	healths := []HealthState{HealthDisabled, HealthUnknown, HealthHealthy, HealthUnhealthy}
	for _, phase := range phases {
		for _, health := range healths {
			want := phase == PhaseRunning && (health == HealthDisabled || health == HealthHealthy)
			if got := (ProcessSnapshot{Phase: phase, Health: health}).Ready(); got != want {
				t.Errorf("%s/%s ready = %v, want %v", phase, health, got, want)
			}
		}
	}
}

// 字段名是 status.json 与 RPC 的对外契约，外部监控依赖它们。
func TestSnapshotJSONFieldNames(t *testing.T) {
	now := time.Now()
	data, err := json.Marshal(ProcessSnapshot{StartedAt: now, NextRestartAt: now, LastExit: &ExitInfo{}, LastError: "x"})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{"name", "displayName", "enabled", "status", "desiredState", "health", "pid", "generation",
		"startedAt", "updatedAt", "restartCount", "nextRestartAt", "lastExit", "lastError"}
	for _, name := range want {
		if _, ok := fields[name]; !ok {
			t.Errorf("field %q is missing: %s", name, data)
		}
	}
	if len(fields) != len(want) {
		t.Errorf("snapshot has %d fields, want %d: %s", len(fields), len(want), data)
	}
}
