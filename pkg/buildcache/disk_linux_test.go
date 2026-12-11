package buildcache

import (
	"path/filepath"
	"testing"
)

func TestUsage(t *testing.T) {
	full, err := (&blockDisk{dir: t.TempDir()}).Usage()
	if err != nil || full <= 0 || full > 1 {
		t.Fatalf("Usage = %v, %v", full, err)
	}
	if _, err := (&blockDisk{dir: filepath.Join(t.TempDir(), "missing")}).Usage(); err == nil {
		t.Fatal("Usage of a missing folder")
	}
}
