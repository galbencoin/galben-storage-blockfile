//go:build !linux && !darwin && !freebsd && !windows

package blockfile

import "errors"

// Available always fails here, so appends with a reserve are rejected on
// unsupported systems.
func Available(path string) (uint64, error) {
	return 0, errors.New("filesystem space check unavailable")
}
