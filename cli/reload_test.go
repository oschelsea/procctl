package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"procctl/process"
)

func TestPrintReloadResultsGroupsByActionAndCountsFailures(t *testing.T) {
	var output bytes.Buffer
	failed := PrintReloadResults(&output, []process.ReloadResult{
		{Name: "api", Action: process.ReloadChanged, Started: true},
		{Name: "broken", Action: process.ReloadChanged, Err: errors.New("旧实例未能确认退出")},
		{Name: "cache", Action: process.ReloadUnchanged, Started: true},
		{Name: "db", Action: process.ReloadUnchanged},
		{Name: "idle", Action: process.ReloadAdded},
		{Name: "legacy", Action: process.ReloadRemoved},
		{Name: "worker", Action: process.ReloadAdded, Started: true},
	})
	if failed != 1 {
		t.Fatalf("failed = %d, want 1", failed)
	}
	text := output.String()
	order := []string{"[新增] idle", "[新增] worker", "[变更] api", "[变更] broken", "[删除] legacy", "[未变] cache", "其余 1 个进程配置未变", "有 1 个进程处理失败"}
	position := 0
	for _, fragment := range order {
		index := strings.Index(text[position:], fragment)
		if index < 0 {
			t.Fatalf("output is missing %q after offset %d:\n%s", fragment, position, text)
		}
		position += index
	}
	for fragment, context := range map[string]string{
		"未启动":         "idle",
		"作为依赖已启动":     "cache",
		"失败: 旧实例未能确认": "broken",
	} {
		line := ""
		for _, candidate := range strings.Split(text, "\n") {
			if strings.Contains(candidate, context) {
				line = candidate
			}
		}
		if !strings.Contains(line, fragment) {
			t.Errorf("line for %s = %q, want it to mention %q", context, line, fragment)
		}
	}
	if strings.Contains(text, " db ") {
		t.Errorf("untouched process should only be counted, not listed:\n%s", text)
	}
}

func TestPrintReloadResultsWithoutChanges(t *testing.T) {
	var output bytes.Buffer
	failed := PrintReloadResults(&output, []process.ReloadResult{
		{Name: "api", Action: process.ReloadUnchanged},
		{Name: "db", Action: process.ReloadUnchanged},
	})
	if failed != 0 || !strings.Contains(output.String(), "配置没有变化，2 个进程均未受影响") {
		t.Fatalf("failed=%d output=%q", failed, output.String())
	}
}
