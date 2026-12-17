//go:build darwin

package scanner

import (
	"golang.org/x/sys/unix"
)

// mountPoints lists where every volume is mounted, from the kernel's
// table (getfsstat), without waiting on any volume.
func mountPoints() ([]string, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	buf := make([]unix.Statfs_t, n+8)
	n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, n)
	for _, fs := range buf[:n] {
		out = append(out, unix.ByteSliceToString(fs.Mntonname[:]))
	}
	return out, nil
}
