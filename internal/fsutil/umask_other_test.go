//go:build !unix

package fsutil

// setUmask is a no-op on platforms without a process umask; file modes apply
// as requested.
func setUmask(mask int) int {
	return 0
}
