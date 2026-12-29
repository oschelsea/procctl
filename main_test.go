package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseArgsOperations(t *testing.T) {
	cases := []struct {
		args           []string
		operation      string
		configFile     string
		configExplicit bool
		daemon         bool
		force          bool
		service        bool
		workdir        string
	}{
		{nil, "", "processes.yml", false, false, false, false, ""},
		{[]string{"start"}, "start", "processes.yml", false, false, false, false, ""},
		{[]string{"stop", "--force"}, "stop", "processes.yml", false, false, true, false, ""},
		{[]string{"status"}, "status", "processes.yml", false, false, false, false, ""},
		{[]string{"restart", "my.yml"}, "restart", "my.yml", true, false, false, false, ""},
		{[]string{"reload"}, "reload", "processes.yml", false, false, false, false, ""},
		{[]string{"reload", "my.yml"}, "reload", "my.yml", true, false, false, false, ""},
		{[]string{"my.yml", "--daemon"}, "", "my.yml", true, true, false, false, ""},
		{[]string{"install"}, "install", "processes.yml", false, false, false, false, ""},
		{[]string{"uninstall"}, "uninstall", "processes.yml", false, false, false, false, ""},
		{[]string{"install", "--workdir", "../b"}, "install", "processes.yml", false, false, false, false, "../b"},
		{[]string{"uninstall", "--workdir=../b"}, "uninstall", "processes.yml", false, false, false, false, "../b"},
		// 配置文件与操作同名时用 --config 指定。
		{[]string{"--config", "start", "--daemon"}, "", "start", true, true, false, false, ""},
		{[]string{"start", "--config=stop"}, "start", "stop", true, false, false, false, ""},
		{[]string{"--service", "--workdir", "D:/products/a", "--config", "a.yml"}, "", "a.yml", true, false, false, true, "D:/products/a"},
		{[]string{"--service", "--workdir=D:/products/b", "--config=b.yml"}, "", "b.yml", true, false, false, true, "D:/products/b"},
	}
	for _, c := range cases {
		opts, err := parseArgs(c.args)
		if err != nil {
			t.Fatalf("parseArgs(%v) error: %v", c.args, err)
		}
		if opts.operation != c.operation || opts.configFile != c.configFile ||
			opts.configExplicit != c.configExplicit || opts.daemonMode != c.daemon ||
			opts.force != c.force || opts.serviceMode != c.service || opts.workdir != c.workdir {
			t.Fatalf("parseArgs(%v) = %+v, want operation=%q config=%q explicit=%v daemon=%v force=%v service=%v workdir=%q",
				c.args, opts, c.operation, c.configFile, c.configExplicit, c.daemon, c.force, c.service, c.workdir)
		}
	}

	invalidCases := [][]string{
		{"--unknown"},
		{"start", "stop"},
		{"reload", "restart"},
		{"a.yml", "b.yml"},
		{"--config=a.yml", "b.yml"},
		{"--config="},
		{"--workdir="},
		// --workdir 只对登记服务有意义：其他操作若忽略它照常执行，就会落到当前目录的产品上。
		{"--workdir", "../b"},
		{"--workdir", "../b", "start"},
		{"stop", "--force", "--workdir=../b"},
		{"--daemon", "--workdir", "../b"},
		{"--workdir", "../b", "status"},
		{"install", "--workdir", "../a", "--workdir=../b"},
		// 不起作用的选项要指出来：uninstall 后面的目录若被忽略，卸载的就是当前目录的产品。
		{"uninstall", "../b"},
		{"uninstall", "--config=b.yml"},
		{"status", "my.yml"},
		{"start", "--force"},
		{"reload", "--force"},
		{"--force"},
		{"start", "--daemon"},
		{"--daemon", "status"},
		{"--service", "--daemon"},
		{"install", "--service"},
	}
	for _, args := range invalidCases {
		if _, err := parseArgs(args); err == nil {
			t.Fatalf("expected error for invalid args %v", args)
		}
	}
}

func TestParseArgsCtl(t *testing.T) {
	cases := []struct {
		args   []string
		action string
		name   string
	}{
		{[]string{"ctl", "status"}, "status", ""},
		{[]string{"ctl", "status", "api"}, "status", "api"},
		{[]string{"ctl", "restart", "api"}, "restart", "api"},
		{[]string{"ctl", "stop-all"}, "stop-all", ""},
		// ctl 之后的参数全部属于 ctl：进程名可以与控制器级操作同名
		{[]string{"ctl", "start", "status"}, "start", "status"},
		{[]string{"ctl", "stop", "restart"}, "stop", "restart"},
	}
	for _, c := range cases {
		opts, err := parseArgs(c.args)
		if err != nil {
			t.Fatalf("parseArgs(%v) error: %v", c.args, err)
		}
		if opts.operation != "ctl" || opts.ctlAction != c.action || opts.ctlName != c.name || opts.configExplicit {
			t.Fatalf("parseArgs(%v) = %+v, want ctl action=%q name=%q", c.args, opts, c.action, c.name)
		}
	}

	invalidCases := [][]string{
		{"ctl"},
		{"ctl", "bogus"},
		{"ctl", "start"},
		{"ctl", "restart", "a", "b"},
		{"ctl", "stop-all", "a"},
		{"ctl", "stop", "a", "--force"},
		{"start", "ctl", "status"},
		// 写在 ctl 之前的选项同样要检查，不能因为后面的参数归 ctl 就放过。
		{"--workdir", "../b", "ctl", "stop-all"},
		{"my.yml", "ctl", "status"},
		{"--config=my.yml", "ctl", "status"},
		{"--force", "ctl", "stop", "a"},
		{"--daemon", "ctl", "status"},
		{"--service", "ctl", "status"},
	}
	for _, args := range invalidCases {
		if _, err := parseArgs(args); err == nil {
			t.Fatalf("expected error for invalid args %v", args)
		}
	}

	for _, args := range [][]string{{"ctl", "--help"}, {"--help", "ctl"}, {"--force", "status", "x.yml", "--help"}} {
		if opts, err := parseArgs(args); err != nil || !opts.help {
			t.Fatalf("parseArgs(%v) should show usage, got %+v, %v", args, opts, err)
		}
	}
}

func TestResolveDefaultConfigFile(t *testing.T) {
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })

	if got := resolveDefaultConfigFile(); got != "processes.yml" {
		t.Fatalf("no config files: got %q, want processes.yml", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte("version: 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := resolveDefaultConfigFile(); got != "config.yml" {
		t.Fatalf("only config.yml: got %q, want config.yml", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "processes.yml"), []byte("version: 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := resolveDefaultConfigFile(); got != "processes.yml" {
		t.Fatalf("both present: got %q, want processes.yml", got)
	}

	// install --workdir 登记另一个产品：默认配置取自那个目录，不受当前目录里有什么影响。
	other := t.TempDir()
	if got, want := defaultConfigFileIn(other), filepath.Join(other, "processes.yml"); got != want {
		t.Fatalf("empty product directory: got %q, want %q", got, want)
	}
	if err := os.WriteFile(filepath.Join(other, "config.yml"), []byte("version: 2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if got, want := defaultConfigFileIn(other), filepath.Join(other, "config.yml"); got != want {
		t.Fatalf("product with config.yml: got %q, want %q", got, want)
	}
}
