// Package metadata contains the core metadata types used across cotfs.
package metadata

// FileInfo describes a file tracked by cotfs. Path is the absolute path of
// the file in the underlying storage system.
type FileInfo struct {
	Id   int64
	Name string
	Path string
}

// TagInfo describes a tag, which is presented as a directory in cotfs.
type TagInfo struct {
	Id   int64
	Text string
}

// UnknownTag is returned by tag lookups when no tag matches.
var UnknownTag = TagInfo{Id: -1}

// UnknownFile is returned by file lookups when no file matches.
var UnknownFile = FileInfo{Id: -1}
