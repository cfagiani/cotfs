package cotfs

import (
	"os"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v3/fuse"
)

// getCreateTime returns the creation time of a file. macOS does not track
// creation time separately, so the inode change time is used.
func getCreateTime(stat os.FileInfo) time.Time {
	if sysStat, ok := stat.Sys().(*syscall.Stat_t); ok {
		return time.Unix(int64(sysStat.Ctimespec.Sec), int64(sysStat.Ctimespec.Nsec))
	}
	return stat.ModTime()
}

// setCreateTimes reports the creation time of a file on the FUSE wire.
// macFUSE's attr struct carries a birth time in addition to the POSIX times;
// it's not populated by the library, so it's set directly here.
func setCreateTimes(attr *fuse.Attr, t time.Time) {
	attr.Crtime_ = uint64(t.Unix())
	attr.Crtimensec_ = uint32(t.Nanosecond())
}
