package control

import (
	"os"
	"testing"
)

func TestSameExecutableCurrentProcess(t *testing.T) {
	if !sameExecutable(os.Getpid()) {
		t.Fatal("current process executable identity should match")
	}
}
