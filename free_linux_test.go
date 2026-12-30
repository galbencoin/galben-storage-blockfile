// Unit used by Linux to count free blocks.

package blockfile

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestBlockSize(t *testing.T) {
	for _, c := range []struct {
		stat unix.Statfs_t
		want uint64
	}{
		{unix.Statfs_t{Bavail: 786432, Bsize: 1048576, Frsize: 4096}, 3221225472},
		{unix.Statfs_t{Bavail: 1000, Bsize: 4096, Frsize: 4096}, 4096000},
		{unix.Statfs_t{Bavail: 1000, Bsize: 4096}, 4096000},
	} {
		if got := availableBytes(c.stat.Bavail, blockSize(&c.stat)); got != c.want {
			t.Fatal("wrong capacity", got, c.want)
		}
	}
}
