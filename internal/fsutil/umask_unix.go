//go:build unix

package fsutil

import "syscall"

// setUmask sets the process file mode creation mask and returns the previous
// value. Test-only helper for verifying umask independence of WriteMode.
func setUmask(mask int) int {
	return syscall.Umask(mask)
}
