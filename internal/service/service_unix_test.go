//go:build !windows

package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSystemdOwnerReadsUnit(t *testing.T) {
	units, product := t.TempDir(), t.TempDir()
	unit := buildSystemdUnit(product, filepath.Join(product, "procctl"), filepath.Join(product, "processes.yml"))
	for name, content := range map[string]string{"procctl-app": unit, "procctl-other": "[Service]\nExecStart=/bin/true\n"} {
		if err := os.WriteFile(filepath.Join(units, name+".service"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	owner := systemdOwner(units)
	if dir, exists, err := owner("procctl-app"); dir != product || !exists || err != nil {
		t.Errorf("installed unit: %q, %v, %v", dir, exists, err)
	}
	if dir, exists, err := owner("procctl-other"); dir != "" || !exists || err != nil {
		t.Errorf("foreign unit: %q, %v, %v", dir, exists, err)
	}
	if _, exists, err := owner("procctl-missing"); exists || err != nil {
		t.Errorf("missing unit: %v, %v", exists, err)
	}
}

// 从未安装过的目录不能报告卸载成功；unit 文件已被删除、只剩启用链接时仍要能清理。
func TestEnabledInSystemd(t *testing.T) {
	units := t.TempDir()
	if enabledInSystemd(units, "procctl-app") {
		t.Error("nothing is enabled in an empty directory")
	}
	wants := filepath.Join(units, "multi-user.target.wants")
	if err := os.Mkdir(wants, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(units, "procctl-app.service"), filepath.Join(wants, "procctl-app.service")); err != nil {
		t.Fatal(err)
	}
	if !enabledInSystemd(units, "procctl-app") {
		t.Error("a dangling link left by an interrupted uninstall was not found")
	}
	if enabledInSystemd(units, "procctl-other") {
		t.Error("another product's link was taken for this one")
	}
}
