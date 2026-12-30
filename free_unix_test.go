//go:build linux || darwin || freebsd

// Free space on Unix systems.

package blockfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAvailableBytes(t *testing.T) {
	for blocks, want := range map[int64]uint64{-1000: 0, -1: 0, 0: 0, 1000: 4096000} {
		if got := availableBytes(blocks, 4096); got != want {
			t.Fatal("signed count", blocks, got)
		}
	}
	if got := availableBytes(uint64(1000), 4096); got != 4096000 {
		t.Fatal("unsigned count", got)
	}
}

func TestAvailable(t *testing.T) {
	dir := t.TempDir()
	if free, err := Available(dir); err != nil || free == 0 {
		t.Fatal("no free space reported", free, err)
	}
	if _, err := Available(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("missing path accepted", err)
	}
}
