package platform

import (
	"os/exec"
	"testing"
)

func TestNewDetachedCommand(t *testing.T) {
	cmd := NewDetachedCommand("procctl", "processes.yml", "--daemon")
	if cmd == nil || cmd.SysProcAttr == nil {
		t.Fatal("expected non-nil Cmd and SysProcAttr")
	}
	var _ *exec.Cmd = cmd
}
