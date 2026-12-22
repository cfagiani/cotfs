package cotfs

import (
	"os"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v3/fuse"
)

// getCreateTime returns the creation time of a file, using the inode change
// time (Linux does not track creation time separately).
func getCreateTime(stat os.FileInfo) time.Time {
	if sysStat, ok := stat.Sys().(*syscall.Stat_t); ok {
		return time.Unix(int64(sysStat.Ctim.Sec), int64(sysStat.Ctim.Nsec))
	}
	return stat.ModTime()
}

// setCreateTimes is a no-op on Linux: the FUSE attr struct has no birth time
// field, and the kernel derives st_birthtime from the inode's own btime.
func setCreateTimes(_ *fuse.Attr, _ time.Time) {}
