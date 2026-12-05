//go:build unix

package dotfiles

import (
	"io/fs"
	"syscall"
)

// fileDevice returns the filesystem device ID of info, used to avoid crossing
// filesystem boundaries when walking directories.
func fileDevice(info fs.FileInfo) (uint64, bool) {
	if info == nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}
