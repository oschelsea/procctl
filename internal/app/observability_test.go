package app

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"procctl/config"
	"procctl/process"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func restoreDefaultLogger(t *testing.T) {
	t.Helper()
	previous := slog.Default()
	t.Cleanup(func() {
		CloseLogWriter()
		slog.SetDefault(previous)
	})
}

// LOG_LEVEL 大小写不敏感，无法识别时按 info 处理；文件日志不含颜色控制符。
func TestLogLevelFromEnvironment(t *testing.T) {
	restoreDefaultLogger(t)
	for value, want := range map[string]string{"debug": "dbg inf wrn err", "": "inf wrn err", "WARN": "wrn err", "Error": "err", "verbose": "inf wrn err"} {
		dir := t.TempDir()
		t.Setenv("LOGGING_DIR", dir)
		t.Setenv("LOG_LEVEL", value)
		if got := LogFilePath(); got != filepath.Join(dir, "procctl.log") {
			t.Fatalf("LogFilePath = %q", got)
		}
		SetupLogging()
		slog.Debug("dbg")
		slog.Info("inf")
		slog.Warn("wrn")
		slog.Error("err")
		CloseLogWriter()
		content := readFile(t, LogFilePath())
		var got []string
		for _, message := range []string{"dbg", "inf", "wrn", "err"} {
			if strings.Contains(content, "msg="+message) {
				got = append(got, message)
			}
		}
		if strings.Join(got, " ") != want || strings.Contains(content, "\x1b[") {
			t.Errorf("LOG_LEVEL=%q logged %v, want %q", value, got, want)
		}
	}
	t.Setenv("LOGGING_DIR", "")
	if got := LogFilePath(); got != filepath.Join("logs", "procctl.log") {
		t.Errorf("default LogFilePath = %q", got)
	}
}

// 日志目录不可用时丢弃日志，不能让写日志的调用方失败。
func TestLogWriterDegradesWhenDirectoryIsUnavailable(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	writeFile(t, blocker, "")
	for name, writer := range map[string]*sizeRollingWriter{
		"rolling": newSizeRollingWriter(filepath.Join(blocker, "logs"), "procctl", 10, 2), "shared": newSharedLogWriter(filepath.Join(blocker, "logs"), "procctl"),
	} {
		writer.warned = true // 不把预期中的警告写到测试输出
		for i := 0; i < 2; i++ {
			if n, err := writer.Write([]byte("line\n")); n != 5 || err != nil {
				t.Errorf("%s: Write = %d, %v", name, n, err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Errorf("%s: Close = %v", name, err)
		}
	}
}

// 滚动失败（归档位置被占用）时继续写当前文件，并在一段时间内不再重试；障碍消失后恢复滚动。
func TestLogWriterKeepsWritingWhenRolloverFails(t *testing.T) {
	dir := t.TempDir()
	occupied := filepath.Join(dir, "procctl.1.log")
	if err := os.MkdirAll(filepath.Join(occupied, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	writer := newSizeRollingWriter(dir, "procctl", 10, 1)
	writer.warned = true
	defer writer.Close()
	for _, line := range []string{"first line\n", "second line\n", "third line\n"} {
		if _, err := writer.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	active := filepath.Join(dir, "procctl.log")
	if got := readFile(t, active); got != "first line\nsecond line\nthird line\n" {
		t.Fatalf("log = %q", got)
	}
	if writer.rolloverRetryAt.IsZero() {
		t.Fatal("no retry was scheduled")
	}
	if err := os.RemoveAll(occupied); err != nil {
		t.Fatal(err)
	}
	writer.rolloverRetryAt = time.Now().Add(-time.Second)
	if _, err := writer.Write([]byte("fourth line\n")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, active); got != "fourth line\n" || !strings.HasPrefix(readFile(t, occupied), "first line\n") {
		t.Fatalf("after recovery the active log is %q", got)
	}
}

func TestColorizeSlogLineLevels(t *testing.T) {
	for level, color := range map[string]string{"DEBUG": "36", "INFO": "32", "WARN": "33", "ERROR": "31", "ERROR+4": "31"} {
		want := "time=x level=\x1b[" + color + "m" + level + "\x1b[0m msg=\"level=INFO\"\n"
		if got := colorizeSlogLine("time=x level=" + level + " msg=\"level=INFO\"\n"); got != want {
			t.Errorf("%s: %q", level, got)
		}
	}
	for _, line := range []string{"", "no level here\n", "level=\n", "level=TRACE msg=x\n"} {
		if got := colorizeSlogLine(line); got != line {
			t.Errorf("%q was changed to %q", line, got)
		}
	}
	var plain bytes.Buffer
	if writer := newANSIColorWriter(&plain, false); writer != &plain {
		t.Error("disabled color must return the original writer")
	}
}

func TestStatusFreshness(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		status *ControllerStatus
		fresh  bool
	}{
		"nil": {nil, false}, "zero": {&ControllerStatus{}, false}, "now": {&ControllerStatus{UpdatedAt: now}, true},
		"just inside": {&ControllerStatus{UpdatedAt: now.Add(-statusFreshness + 5*time.Second)}, true},
		"expired":     {&ControllerStatus{UpdatedAt: now.Add(-statusFreshness - time.Second)}, false},
		"future":      {&ControllerStatus{UpdatedAt: now.Add(time.Hour)}, false},
	} {
		if got := tc.status.IsFresh(); got != tc.fresh {
			t.Errorf("%s: fresh = %v, want %v", name, got, tc.fresh)
		}
	}
}

func TestReadControllerStatusToleratesBadFiles(t *testing.T) {
	dir := t.TempDir()
	if st := ReadControllerStatus(dir); st != nil {
		t.Errorf("missing file: %+v", st)
	}
	for _, content := range []string{"", "{", "[]", `{"updatedAt": 5}`} {
		writeFile(t, filepath.Join(dir, StatusFileName), content)
		if st := ReadControllerStatus(dir); st != nil {
			t.Errorf("%q: %+v", content, st)
		}
	}
}

// status.json 是给外部监控读的：字段名、schemaVersion 与 disabled 进程都属于契约。
func TestStatusFileContract(t *testing.T) {
	disabled := appTestSpec("off", "")
	disabled.Enabled = false
	controller := newAppTestController(t, appTestSpec("api", "接口服务"), disabled)
	path := filepath.Join(t.TempDir(), "nested", StatusFileName)
	writer := NewStatusWriter(controller, path, "C:/product/processes.yml")
	writer.WriteNow()
	var document map[string]any
	if err := json.Unmarshal([]byte(readFile(t, path)), &document); err != nil {
		t.Fatal(err)
	}
	if document["schemaVersion"] != float64(2) || document["controllerPid"] != float64(os.Getpid()) || document["state"] != "STARTING" ||
		document["configFile"] != "C:/product/processes.yml" || document["updatedAt"] == nil {
		t.Errorf("header = %v", document)
	}
	entries := document["processes"].([]any)
	if len(entries) != 2 {
		t.Fatalf("processes = %v", entries)
	}
	api := entries[0].(map[string]any)
	for field, want := range map[string]any{"name": "api", "displayName": "接口服务", "enabled": true, "status": "STOPPED", "desiredState": "DOWN",
		"health": "DISABLED", "pid": float64(-1), "generation": float64(0), "restartCount": float64(0)} {
		if api[field] != want {
			t.Errorf("%s = %v, want %v", field, api[field], want)
		}
	}
	if entries[1].(map[string]any)["enabled"] != false {
		t.Errorf("disabled entry = %v", entries[1])
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}
}

func TestReportStatusSummarizesPhases(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&output, nil)))
	defer slog.SetDefault(previous)
	failing := appTestSpec("broken", "")
	failing.Exec.Command = "procctl-no-such-program"
	disabled := appTestSpec("off", "")
	disabled.Enabled = false
	controller := newAppTestController(t, failing, appTestSpec("idle", ""), disabled)
	ctx, cancel := contextWithTimeout(10 * time.Second)
	defer cancel()
	if err := controller.StartProcess(ctx, "broken"); err == nil {
		t.Fatal("missing command was started")
	}
	output.Reset()
	reportStatus(controller)
	if got := output.String(); !strings.Contains(got, "总进程数: 2, 运行中: 0, [], 失败: 1, [broken]") {
		t.Errorf("report = %s", got)
	}
	if snapshot, _ := controller.Snapshot("broken"); snapshot.Phase != process.PhaseFailed {
		t.Errorf("snapshot = %+v", snapshot)
	}
}

func TestLoadConfigReportsErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "processes.yml")
	if _, err := LoadConfig(path); err == nil {
		t.Error("missing file was accepted")
	}
	writeReloadConfig(t, path, reloadTestProcess{name: "web", revision: "1"})
	cfg, err := LoadConfig(path)
	if err != nil || len(cfg.Specs) != 1 || cfg.Specs[0].Restart.Policy != config.RestartNever {
		t.Errorf("config = %+v, %v", cfg, err)
	}
}
