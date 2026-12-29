package main

import (
	"io"
	"os"
	"strings"
	"testing"
)

func TestParseArgsFlags(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		check func(*options) bool
	}{
		{[]string{"-d"}, func(o *options) bool { return o.daemonMode && o.operation == "" }},
		{[]string{"-h"}, func(o *options) bool { return o.help }},
		{[]string{"--help", "start"}, func(o *options) bool { return o.help }},
		{[]string{"-v"}, func(o *options) bool { return o.version }},
		{[]string{"--version"}, func(o *options) bool { return o.version }},
		{[]string{"--config", "a.yml", "start"}, func(o *options) bool { return o.configExplicit && o.configFile == "a.yml" && o.operation == "start" }},
		{[]string{"start", "--config=a b.yml"}, func(o *options) bool { return o.configFile == "a b.yml" }},
		{[]string{"--config", "start"}, func(o *options) bool { return o.configFile == "start" && o.operation == "" }},
		{[]string{"stop", "a.yml", "--force"}, func(o *options) bool { return o.force && o.configFile == "a.yml" }},
		{[]string{"ctl", "status", "-h"}, func(o *options) bool { return o.help }},
	} {
		if opts, err := parseArgs(tc.args); err != nil || !tc.check(opts) {
			t.Errorf("parseArgs(%q) = %+v, %v", tc.args, opts, err)
		}
	}
	for _, args := range [][]string{
		{"--config"}, {"--workdir"}, {"start", "--config"}, {"--config", "a.yml", "--config", "b.yml"}, {"a.yml", "--config=b.yml"},
		// 空值通常来自脚本中未设置的变量：不能当作没写，去操作当前目录的产品或默认配置。
		{"uninstall", "--workdir", ""}, {"install", "--workdir="}, {"stop", "--config", ""}, {"start", "--config="}, {"start", ""},
		{"--config=a.yml", "--config=b.yml"}, {"-x"}, {"--Daemon"}, {"start", "start"}, {"status", "a.yml", "extra"},
	} {
		if opts, err := parseArgs(args); err == nil {
			t.Errorf("parseArgs(%q) = %+v, want an error", args, opts)
		}
	}
}

func TestFileExistsIgnoresDirectories(t *testing.T) {
	dir := t.TempDir()
	if fileExists(dir) || fileExists(dir+"/missing") {
		t.Fatal("a directory or missing path is not a config file")
	}
	t.Chdir(dir)
	if err := os.Mkdir("processes.yml", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("config.yml", nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveDefaultConfigFile(); got != "config.yml" {
		t.Fatalf("default config = %q", got)
	}
}

// 帮助必须列出每个操作，否则新增的命令无从发现。
func TestUsageMentionsEveryOperation(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdout
	os.Stdout = writer
	output := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(reader)
		output <- string(data)
	}()
	printUsage()
	os.Stdout = previous
	_ = writer.Close()
	text := <-output
	for _, operation := range []string{"start", "stop", "restart", "reload", "status", "ctl status", "ctl start", "ctl stop", "ctl restart", "ctl stop-all", "install", "uninstall"} {
		if !strings.Contains(text, "procctl "+operation) {
			t.Errorf("usage does not mention %q", operation)
		}
	}
	if !strings.Contains(text, "procctl stop [config.yml] [--force]") || !strings.Contains(text, "procctl restart [config.yml] [--force]") {
		t.Errorf("usage should show that stop and restart accept --force:\n%s", text)
	}
	if !strings.Contains(text, "--daemon") || !strings.Contains(text, "--force") || !strings.Contains(text, version) {
		t.Errorf("usage lacks flags or version:\n%s", text)
	}
}
