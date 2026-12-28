package blockfile

import "golang.org/x/sys/unix"

// Linux counts blocks in fragments. Bsize is only the preferred transfer size.
func blockSize(s *unix.Statfs_t) uint64 {
	if s.Frsize != 0 {
		return uint64(s.Frsize)
	}
	return uint64(s.Bsize)
}
