//go:build unix

package storage

import (
	"io/fs"
	"strconv"
	"syscall"
)

// blobFileIdentity names the file behind info: its device and inode.
func blobFileIdentity(info fs.FileInfo) string {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return strconv.FormatUint(uint64(stat.Dev), 10) + ":" + strconv.FormatUint(uint64(stat.Ino), 10)
	}
	return ""
}
