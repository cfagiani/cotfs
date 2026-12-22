package cotfs

import (
	"os"
	"time"

	"github.com/hanwen/go-fuse/v3/fuse"
)

// getCreateTime returns the creation time of a file. Windows-specific
// creation time retrieval is not implemented; the modification time is used.
func getCreateTime(stat os.FileInfo) time.Time {
	return stat.ModTime()
}

// setCreateTimes is a no-op: the FUSE attr struct has no birth time field.
func setCreateTimes(_ *fuse.Attr, _ time.Time) {}
