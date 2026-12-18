package cli

import "testing"

func TestSplitShellCommand(t *testing.T) {
	cases := []struct {
		line    string
		wantCmd string
		wantArg string
	}{
		{"status", "status", ""},
		{"  STATUS   demo  ", "status", "demo"},
		{"start\tdemo", "start", "demo"},
		{"restart\t\tmy-service ", "restart", "my-service"},
		{"", "", ""},
	}
	for _, c := range cases {
		cmd, arg := splitShellCommand(c.line)
		if cmd != c.wantCmd || arg != c.wantArg {
			t.Fatalf("splitShellCommand(%q) = (%q, %q), want (%q, %q)", c.line, cmd, arg, c.wantCmd, c.wantArg)
		}
	}
}
