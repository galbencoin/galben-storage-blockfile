//go:build linux || darwin || freebsd

package blockfile

import "golang.org/x/sys/unix"

// Available returns the free bytes that an unprivileged process can use on
// the volume that contains path.
func Available(path string) (uint64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return 0, err
	}
	return availableBytes(s.Bavail, blockSize(&s)), nil
}

// FreeBSD reports a negative count once only the reserved space remains.
func availableBytes[T int64 | uint64](blocks T, size uint64) uint64 {
	if blocks < 0 {
		return 0
	}
	return uint64(blocks) * size
}
