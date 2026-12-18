package model

import (
	"os"
	"testing"
)

func TestIsPidAlive(t *testing.T) {
	if !IsPidAlive(os.Getpid()) {
		t.Fatalf("current process pid %d should be alive", os.Getpid())
	}
	if IsPidAlive(0) || IsPidAlive(-1) {
		t.Fatal("non-positive pid should not be alive")
	}
}
