package main

import "testing"

func TestParseArgsOperations(t *testing.T) {
	cases := []struct {
		args       []string
		operation  string
		configFile string
		daemon     bool
		force      bool
		service    bool
		workdir    string
	}{
		{nil, "", "processes.yml", false, false, false, ""},
		{[]string{"start"}, "start", "processes.yml", false, false, false, ""},
		{[]string{"stop", "--force"}, "stop", "processes.yml", false, true, false, ""},
		{[]string{"status"}, "status", "processes.yml", false, false, false, ""},
		{[]string{"restart", "my.yml"}, "restart", "my.yml", false, false, false, ""},
		{[]string{"my.yml", "--daemon"}, "", "my.yml", true, false, false, ""},
		{[]string{"install"}, "install", "processes.yml", false, false, false, ""},
		{[]string{"uninstall"}, "uninstall", "processes.yml", false, false, false, ""},
		{[]string{"--service", "--workdir", "D:/products/a", "--config", "a.yml"}, "", "a.yml", false, false, true, "D:/products/a"},
	}
	for _, c := range cases {
		opts, err := parseArgs(c.args)
		if err != nil {
			t.Fatalf("parseArgs(%v) error: %v", c.args, err)
		}
		if opts.operation != c.operation || opts.configFile != c.configFile ||
			opts.daemonMode != c.daemon || opts.force != c.force ||
			opts.serviceMode != c.service || opts.workdir != c.workdir {
			t.Fatalf("parseArgs(%v) = %+v, want operation=%q config=%q daemon=%v force=%v service=%v workdir=%q",
				c.args, opts, c.operation, c.configFile, c.daemon, c.force, c.service, c.workdir)
		}
	}

	if _, err := parseArgs([]string{"--unknown"}); err == nil {
		t.Fatal("expected error for unknown flag")
	}
}
