//go:build darwin

package scanner

import (
	"io/fs"
	"syscall"
	"time"
)

// birthTime is when the file was made, where the filesystem keeps it.
func birthTime(fi fs.FileInfo) (time.Time, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(st.Birthtimespec.Unix()), true
}
