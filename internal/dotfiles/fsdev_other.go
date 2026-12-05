//go:build !unix

package dotfiles

import "io/fs"

// fileDevice returns (0, false) on platforms without Unix Stat_t device IDs.
func fileDevice(fs.FileInfo) (uint64, bool) {
	return 0, false
}
