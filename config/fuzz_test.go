package config

import (
	"io"
	"log/slog"
	"os"
	"testing"
)

// 任意内容的配置文件只能得到错误或有效的配置，不能让程序崩溃；同一内容两次加载的结果必须相等，
// 否则没有改动的进程会在 reload 时被重启。
// 平时只运行下面的种子；深入查找时执行 go test ./config -run '^$' -fuzz FuzzLoad -fuzztime 2m。
func FuzzLoad(f *testing.F) {
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.Cleanup(func() { slog.SetDefault(previous) })
	example, err := os.ReadFile("../processes.yml")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(string(example))
	f.Add("version: 2\nprocesses:\n  - &a {name: a, exec: {command: x, args: [\"${A:}\", '${LATEST_SEMANTIC_VERSION}']}}\n" +
		"  - {<<: *a, name: b, dependencies: [a], health: {type: tcp, address: ':80'}, output: {maxSize: 1.5GB}}\n")
	f.Add("a: &x [*x]\nversion: 2\nprocesses: *x\n")
	f.Add("version: 2\nprocesses:\n  - {<<: 00, {}}\n") // 曾使 yaml 库 panic
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, content string) {
		first, err := NewConfigLoader().loadConfigAt(content, dir)
		if err != nil {
			return
		}
		if err := ValidateSpecs(first.Specs); err != nil {
			t.Fatalf("loaded config is invalid: %v", err)
		}
		second, err := NewConfigLoader().loadConfigAt(content, dir)
		if err != nil || len(second.Specs) != len(first.Specs) {
			t.Fatalf("second load: %d processes, %v; first load had %d", len(second.Specs), err, len(first.Specs))
		}
		for i := range first.Specs {
			if !first.Specs[i].Equal(second.Specs[i]) {
				t.Fatalf("process %s differs between two loads", first.Specs[i].Name)
			}
		}
	})
}
