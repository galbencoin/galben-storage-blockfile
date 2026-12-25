//go:build !linux && !darwin && !freebsd && !windows

package blockfile

import "errors"

func Available(path string) (uint64, error) {
	return 0, errors.New("filesystem space check unavailable")
}
