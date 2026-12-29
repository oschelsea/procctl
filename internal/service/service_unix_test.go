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
