//go:build darwin || freebsd

package blockfile

import "golang.org/x/sys/unix"

// blockSize returns the unit in which the system counts free blocks.
func blockSize(s *unix.Statfs_t) uint64 { return uint64(s.Bsize) }
