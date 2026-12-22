// Package storage abstracts the file storage system that backs cotfs, so
// that the filesystem can be tested (and, eventually, extended) without
// touching the local OS.
package storage

import (
	"io"
	"os"
)

// FileStorage is an abstraction over the file storage system.
type FileStorage interface {
	Open(name string) (File, error)
	Stat(name string) (os.FileInfo, error)
}

// File is an open file in the storage system.
type File interface {
	io.Closer
	io.Reader
	// ReaderAt allows reads at explicit offsets, which FUSE read requests
	// require.
	io.ReaderAt
	Stat() (os.FileInfo, error)
}

// LocalFileStorage implements FileStorage using the local OS filesystem.
type LocalFileStorage struct{}

// Open opens a local file by delegating to os.Open.
func (LocalFileStorage) Open(name string) (File, error) { return os.Open(name) }

// Stat stats a local file by delegating to os.Stat.
func (LocalFileStorage) Stat(name string) (os.FileInfo, error) { return os.Stat(name) }
