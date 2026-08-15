package control

import (
	"os"
	"path/filepath"
	"testing"

	"procctl/internal/app"
)

func TestControlCommandWrite(t *testing.T) {
	dir := t.TempDir()
	if err := writeControlCommand(dir, "shutdown"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, app.ControlFileName))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "shutdown\n" {
		t.Fatalf("control file content = %q", string(data))
	}
}
