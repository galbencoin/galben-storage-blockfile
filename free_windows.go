package blockfile

import "golang.org/x/sys/windows"

// Available returns the free bytes that the current user can use on the
// volume that contains path.
func Available(path string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var free uint64
	err = windows.GetDiskFreeSpaceEx(p, &free, nil, nil)
	return free, err
}
