//go:build !windows

package downloadoff

import "syscall"

// availableBytes is the space an unprivileged writer can still use on the
// volume holding path.
func availableBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}
