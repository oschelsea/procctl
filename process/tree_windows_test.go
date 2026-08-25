//go:build windows

package process

import (
	"os/exec"
	"testing"
)

func TestSetupSysProcAttrUsesNoWindowFlag(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "exit", "0")
	setupSysProcAttr(cmd, false)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr 未设置")
	}
	if cmd.SysProcAttr.CreationFlags != createNoWindow {
		t.Fatalf("CreationFlags = %#x，want %#x", cmd.SysProcAttr.CreationFlags, createNoWindow)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("HideWindow = false，want true")
	}
}

func TestSetupSysProcAttrDetachesVisibleWrapper(t *testing.T) {
	cmd := exec.Command("cmd", "/c", "exit", "0")
	setupSysProcAttr(cmd, true)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr 未设置")
	}
	if cmd.SysProcAttr.CreationFlags != detachedProcess {
		t.Fatalf("CreationFlags = %#x，want %#x", cmd.SysProcAttr.CreationFlags, detachedProcess)
	}
	if cmd.SysProcAttr.HideWindow {
		t.Fatal("HideWindow = true，want false")
	}
}
