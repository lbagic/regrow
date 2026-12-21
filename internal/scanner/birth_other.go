//go:build !darwin

package scanner

import (
	"io/fs"
	"time"
)

// birthTime is unknown here: every transcript then counts.
func birthTime(fs.FileInfo) (time.Time, bool) { return time.Time{}, false }
