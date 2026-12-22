// Package cotfs implements a FUSE filesystem that organizes files by tags.
// Tags are presented as directories; a file appears in every directory whose
// tag path is a subset of the file's tags.
package cotfs

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v3/fs"
	"github.com/hanwen/go-fuse/v3/fuse"

	"github.com/cfagiani/cotfs/internal/pkg/db"
	"github.com/cfagiani/cotfs/internal/pkg/metadata"
	"github.com/cfagiani/cotfs/internal/pkg/storage"
)

// errNotEmpty is returned when removing a directory would leave files
// untagged.
var errNotEmpty = syscall.ENOTEMPTY

// Compile-time checks that our node types implement the interfaces the FUSE
// server requires.
var (
	_ fs.InodeEmbedder  = (*Dir)(nil)
	_ fs.InodeEmbedder  = (*File)(nil)
	_ fs.NodeGetattrer  = (*Dir)(nil)
	_ fs.NodeGetattrer  = (*File)(nil)
	_ fs.NodeLookuper   = (*Dir)(nil)
	_ fs.NodeReaddirer  = (*Dir)(nil)
	_ fs.NodeMkdirer    = (*Dir)(nil)
	_ fs.NodeSymlinker  = (*Dir)(nil)
	_ fs.NodeLinker     = (*Dir)(nil)
	_ fs.NodeUnlinker   = (*Dir)(nil)
	_ fs.NodeRmdirer    = (*Dir)(nil)
	_ fs.NodeOpener     = (*File)(nil)
	_ fs.NodeReadlinker = (*File)(nil)
	_ fs.FileReader     = (*FileHandle)(nil)
	_ fs.FileReleaser   = (*FileHandle)(nil)
)

// Mount mounts the filesystem at the given mount point, storing its metadata
// in the database at metadataPath. It blocks until the filesystem is
// unmounted.
func Mount(metadataPath, mountPoint string, storageSystem storage.FileStorage) error {
	database, err := db.Open(metadataPath)
	if err != nil {
		return err
	}
	defer database.Close()

	// Best-effort unmount in case we're already mounted; the error is
	// irrelevant if the mount point is not currently in use.
	if m, err := fuse.NewMount(mountPoint); err == nil {
		_ = m.Unmount()
	}

	// No entry or attribute timeouts are configured: cotfs presents database
	// state that can change at any time, and macFUSE has no cache
	// invalidation, so entries and attributes are revalidated against the
	// database on every access.
	options := &fs.Options{
		MountOptions: fuse.MountOptions{
			FsName: "cotfs",
			Name:   "cotfs",
			// "local" makes macOS treat the volume as a local disk, and
			// "volname" names it in Finder. Both are macFUSE mount options.
			Options: []string{"local", "volname=Media Filesystem"},
		},
		RootStableAttr: &fs.StableAttr{Ino: fuse.FUSE_ROOT_ID},
	}

	root := newRootDir(database, mountPoint, storageSystem)
	server, err := fs.Mount(mountPoint, root, options)
	if err != nil {
		return err
	}
	// Block until the filesystem is unmounted.
	server.Wait()
	return nil
}

// newRootDir creates the root directory of a cotfs filesystem.
func newRootDir(database *sql.DB, mountPoint string, storageSystem storage.FileStorage) *Dir {
	return &Dir{
		database:      database,
		mountPoint:    mountPoint,
		storageSystem: storageSystem,
	}
}

// fileIno returns the kernel inode number for a file record. The database ID
// uniquely identifies the file, so the same file seen under different tag
// directories is recognized as the same kernel inode (a hard link). IDs start
// at 1, which is reserved for the root directory, so they're offset by one.
func fileIno(id int64) uint64 {
	return uint64(id) + 1
}

// Dir is a directory in the cotfs filesystem, corresponding to a set of tags
// that co-occur. The root directory has a nil path.
type Dir struct {
	fs.Inode
	database *sql.DB
	// nil for the root directory
	path          []metadata.TagInfo
	mountPoint    string
	storageSystem storage.FileStorage
}

// Getattr describes the directory. All cotfs directories are plain directories.
func (d *Dir) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	dirAttrs(&out.Attr)
	return 0
}

// dirAttrs describes a cotfs directory. Only the permission bits are set;
// the file type comes from the inode's stable attributes.
func dirAttrs(attr *fuse.Attr) {
	attr.Size = 0
	attr.Mode = 0o755
	setOwner(attr)
}

// setOwner attributes an inode to the user who mounted the filesystem.
// cotfs inodes are cotfs records, not the underlying files, and macFUSE
// enforces kernel-side permission checks against the reported owner:
// without this, the mounting user is denied write access to their own
// volume (uid 0, mode 0755).
func setOwner(attr *fuse.Attr) {
	attr.Uid = uint32(os.Getuid())
	attr.Gid = uint32(os.Getgid())
}

// Symlink responds to symlink calls by adding the tags corresponding to the
// link target to the file. If the target lives outside the cotfs filesystem,
// a new file record is created pointing at the underlying file. The new entry
// is presented as a symlink to the underlying file (see handleCrossDeviceLink
// for why).
func (d *Dir) Symlink(ctx context.Context, target, _ string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	ops, attr, errno := d.symlinkEntry(target)
	if errno != 0 {
		return nil, errno
	}
	if errno := fillAttrs(ops, &out.Attr); errno != 0 {
		return nil, errno
	}
	return d.NewInode(ctx, ops, attr), 0
}

// symlinkEntry implements the Symlink operation without creating an inode, so
// that it can be tested without a running server. It returns the operations
// for the new entry and its stable attributes.
func (d *Dir) symlinkEntry(target string) (fs.InodeEmbedder, fs.StableAttr, syscall.Errno) {
	if d.path == nil {
		// Links in the root would create untagged files.
		return nil, fs.StableAttr{}, syscall.EPERM
	}
	absDirPath, fileName := convertToAbsolutePath(d.path, target, d.mountPoint)
	if strings.HasPrefix(absDirPath, d.mountPoint) {
		return d.handleWithinFSLink(absDirPath, fileName)
	}
	// The target is a real file outside our filesystem.
	return d.handleCrossDeviceLink(absDirPath, fileName)
}

// handleCrossDeviceLink handles linking to a file that resides outside this
// cotfs filesystem. It ensures a file record exists for the target — only
// one record per absolute path is permitted — and applies the tags from the
// destination directory to it.
func (d *Dir) handleCrossDeviceLink(absDirPath, fileName string) (fs.InodeEmbedder, fs.StableAttr, syscall.Errno) {
	fi, err := d.storageSystem.Stat(filepath.Join(absDirPath, fileName))
	if err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	if fi.IsDir() {
		// TODO: if the target is a directory, recursively traverse it and add
		// all the files, treating intermediate subdirs as tags; for now, just
		// refuse.
		return nil, fs.StableAttr{}, syscall.EPERM
	}
	// EnsureFileInPath creates the record if needed and tags it; if the file
	// is already known, this just adds any missing tags. We use the existing
	// file name regardless of what the link specified.
	info, err := db.EnsureFileInPath(d.database, fileName, absDirPath, d.path)
	if err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	node := &File{fileInfo: info, storage: d.storageSystem}
	// Present the new entry as a symlink to the underlying file; without
	// this, ln reports "invalid argument" when linking a file. The mode type
	// is part of an inode's identity and cannot change afterwards, so the
	// entry stays a symlink for as long as the kernel caches it; once the
	// cache expires, a fresh lookup presents it as a regular file. It gets an
	// automatically assigned inode number, because the same file record may
	// already be known as a regular file under a different directory.
	attr := fs.StableAttr{Mode: syscall.S_IFLNK}
	return node, attr, 0
}

// handleWithinFSLink handles creation of a link to a file that is already
// managed by cotfs by applying the tags from the destination directory to the
// file. An error is returned if any of the tags in the path don't exist or
// the file doesn't exist.
func (d *Dir) handleWithinFSLink(absDirPath, fileName string) (fs.InodeEmbedder, fs.StableAttr, syscall.Errno) {
	// Strip the mount point off and convert the remainder to a set of tags.
	noMountPath := strings.TrimPrefix(absDirPath, d.mountPoint)
	noMountPath = strings.TrimPrefix(noMountPath, string(os.PathSeparator))
	path, err := convertPathToTags(d.database, noMountPath)
	if err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	files, err := db.GetFilesWithTags(d.database, path, fileName)
	if err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	if len(files) == 0 {
		return nil, fs.StableAttr{}, syscall.ENOENT
	}
	if len(files) > 1 {
		// More than one file matches; the reference is ambiguous.
		return nil, fs.StableAttr{}, syscall.EPERM
	}
	if err := db.TagFile(d.database, files[0].Id, d.path); err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	node := &File{fileInfo: files[0], storage: d.storageSystem}
	// See handleCrossDeviceLink for why new links are presented as symlinks
	// with automatically assigned inode numbers.
	attr := fs.StableAttr{Mode: syscall.S_IFLNK}
	return node, attr, 0
}

// convertPathToTags converts an absolute directory path (relative to the
// mount point) to a slice of tag info.
func convertPathToTags(database *sql.DB, dirPath string) ([]metadata.TagInfo, error) {
	tokens := strings.Split(dirPath, string(os.PathSeparator))
	tags := make([]metadata.TagInfo, len(tokens))
	for i, token := range tokens {
		var (
			tagInfo metadata.TagInfo
			err     error
		)
		if i == 0 {
			// At the root: just look up the tag.
			tagInfo, err = db.GetTag(database, token)
		} else {
			// Otherwise, look for a tag that co-occurs with the previous one.
			tagInfo, err = db.GetCoincidentTag(database, token, tags[i-1].Text)
		}
		if err != nil {
			return nil, err
		}
		if tagInfo.Id == metadata.UnknownTag.Id {
			return nil, syscall.ENOENT
		}
		tags[i] = tagInfo
	}
	return tags, nil
}

// convertToAbsolutePath converts a path to an absolute path, treating the
// given tag path as the current working directory (used when resolving
// relative paths). ".." tokens that would escape above the filesystem root
// are clamped at the root.
func convertToAbsolutePath(path []metadata.TagInfo, newPath, mountPoint string) (string, string) {
	if strings.HasPrefix(newPath, string(os.PathSeparator)) {
		// Already an absolute path.
		dir, file := filepath.Split(newPath)
		return filepath.Clean(dir), file
	}
	// Build the working directory from the mount point and the current tags.
	cwd := strings.Split(mountPoint, string(os.PathSeparator))
	if cwd[0] == "" {
		// POSIX absolute mount points start with a separator, which produces
		// an empty first element.
		cwd = cwd[1:]
	}
	for _, tag := range path {
		cwd = append(cwd, tag.Text)
	}

	// Apply the tokens in the new path to the working directory. The last
	// token is always the file name.
	var fileName string
	tokens := strings.Split(newPath, string(os.PathSeparator))
	for i, token := range tokens {
		switch {
		case token == "" || token == ".":
			continue
		case i == len(tokens)-1:
			fileName = token
		case token == "..":
			if len(cwd) > 0 {
				cwd = cwd[:len(cwd)-1]
			}
		default:
			cwd = append(cwd, token)
		}
	}
	return filepath.Clean(string(os.PathSeparator) + strings.Join(cwd, string(os.PathSeparator))), fileName
}

// Link responds to hard link requests by applying the tags corresponding to
// the destination directory to the file. Only files can be linked, and links
// in the root are not allowed (they would be untagged files).
func (d *Dir) Link(_ context.Context, target fs.InodeEmbedder, _ string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	node, errno := d.linkEntry(target)
	if errno != 0 {
		return nil, errno
	}
	if errno := fillAttrs(node, &out.Attr); errno != 0 {
		return nil, errno
	}
	// Return the target's existing inode, so that the kernel treats the new
	// name as a hard link to it.
	return node.EmbeddedInode(), 0
}

// linkEntry implements the Link operation: it tags the target file with the
// tags of the destination directory.
func (d *Dir) linkEntry(target fs.InodeEmbedder) (*File, syscall.Errno) {
	if d.path == nil {
		return nil, syscall.EPERM
	}
	node, ok := target.(*File)
	if !ok {
		// Only files can be linked into a directory.
		return nil, syscall.EPERM
	}
	// Ignore the requested name; the file keeps its existing name. Linking is
	// just a matter of tagging.
	if err := db.TagFile(d.database, node.fileInfo.Id, d.path); err != nil {
		return nil, fuse.ToErrno(err)
	}
	return node, 0
}

// Mkdir responds to mkdir calls by creating a tag and linking it to the tags
// in the current path.
func (d *Dir) Mkdir(ctx context.Context, name string, _ uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	node, errno := d.mkdirEntry(name)
	if errno != 0 {
		return nil, errno
	}
	dirAttrs(&out.Attr)
	return d.NewInode(ctx, node, fs.StableAttr{Mode: syscall.S_IFDIR}), 0
}

// mkdirEntry implements the Mkdir operation without creating an inode, so
// that it can be tested without a running server.
func (d *Dir) mkdirEntry(name string) (fs.InodeEmbedder, syscall.Errno) {
	tag, err := db.AddTag(d.database, name, d.path)
	if err != nil {
		return nil, fuse.ToErrno(err)
	}
	return &Dir{
		database:      d.database,
		path:          appendIfNotFound(d.path, tag),
		mountPoint:    d.mountPoint,
		storageSystem: d.storageSystem,
	}, 0
}

// Unlink responds to rm by untagging a file, pushing the file "up" a
// directory.
func (d *Dir) Unlink(_ context.Context, name string) syscall.Errno {
	return d.handleFileRm(name)
}

// Rmdir responds to rmdir by disassociating a tag with its parent tag or, if
// at the root, by removing the tag entirely.
func (d *Dir) Rmdir(_ context.Context, name string) syscall.Errno {
	return d.handleTagRm(name)
}

// handleTagRm disassociates a tag with its parent tag or, if at the root,
// removes the tag entirely. Removals are rejected if the removal would leave
// any file untagged.
func (d *Dir) handleTagRm(name string) syscall.Errno {
	var dirTag metadata.TagInfo
	var err error
	if len(d.path) > 0 {
		dirTag, err = db.GetCoincidentTag(d.database, name, d.path[0].Text)
	} else {
		dirTag, err = db.GetTag(d.database, name)
	}
	if err != nil {
		return fuse.ToErrno(err)
	}
	if dirTag.Id == metadata.UnknownTag.Id {
		return syscall.ENOENT
	}
	// If any files have ONLY this tag, refuse to remove because "not empty".
	count, err := db.GetFileCountWithSingleTag(d.database, dirTag)
	if err != nil {
		return fuse.ToErrno(err)
	}
	if count > 0 {
		return errNotEmpty
	}

	// Remove the tag from files with this particular set of tags (essentially
	// pushing them "up" a directory).
	if err := db.UntagFiles(d.database, appendIfNotFound(d.path, dirTag)); err != nil {
		return fuse.ToErrno(err)
	}
	// Remove the tag_assoc record for the parent, if there is one.
	if len(d.path) > 0 {
		if err := db.UnassociateTag(d.database, d.path[len(d.path)-1], dirTag); err != nil {
			return fuse.ToErrno(err)
		}
	}
	// If no files are tagged with it anymore, remove the tag itself.
	count, err = db.CountFilesWithTag(d.database, dirTag)
	if err != nil {
		return fuse.ToErrno(err)
	}
	if count == 0 {
		return fuse.ToErrno(db.DeleteTag(d.database, dirTag))
	}
	// The tag is still referenced by files in other directories, so it
	// can't be removed entirely.
	return errNotEmpty
}

// handleFileRm removes a tag from a file, pushing the file "up" a directory.
func (d *Dir) handleFileRm(name string) syscall.Errno {
	if len(d.path) == 0 {
		// Files are not allowed at the root.
		return syscall.ENOENT
	}
	files, err := db.GetFilesWithTags(d.database, d.path, name)
	if err != nil {
		return fuse.ToErrno(err)
	}
	if len(files) == 0 {
		return syscall.ENOENT
	}
	tagId := d.path[len(d.path)-1].Id
	for _, file := range files {
		if err := db.UntagFile(d.database, file.Id, tagId); err != nil {
			return fuse.ToErrno(err)
		}
	}
	return 0
}

// Lookup looks up a single name within a directory. Names can be either a
// co-occurring tag or a file.
func (d *Dir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	ops, attr, errno := d.lookupEntry(name)
	if errno != 0 {
		return nil, errno
	}
	if errno := fillAttrs(ops, &out.Attr); errno != 0 {
		return nil, errno
	}
	return d.NewInode(ctx, ops, attr), 0
}

// lookupEntry implements the Lookup operation without creating an inode, so
// that it can be tested without a running server. It returns the operations
// for the named entry and its stable attributes.
func (d *Dir) lookupEntry(name string) (fs.InodeEmbedder, fs.StableAttr, syscall.Errno) {
	var (
		foundTag metadata.TagInfo
		err      error
	)
	if len(d.path) == 0 {
		foundTag, err = db.GetTag(d.database, name)
	} else {
		// Check whether the name corresponds to a directory by looking for a
		// tag that co-occurs with the current path. It doesn't matter which
		// tag we use for the check, so just pick the first.
		foundTag, err = db.GetCoincidentTag(d.database, name, d.path[0].Text)
	}
	if err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	if foundTag.Id != metadata.UnknownTag.Id {
		// Since we don't allow file listing in the root, this must be a
		// directory. Directories get automatically assigned inode numbers:
		// the same tag can appear under more than one parent directory, and
		// a kernel directory inode may not have more than one parent.
		attr := fs.StableAttr{Mode: syscall.S_IFDIR}
		return &Dir{
			database:      d.database,
			path:          appendIfNotFound(d.path, foundTag),
			mountPoint:    d.mountPoint,
			storageSystem: d.storageSystem,
		}, attr, 0
	}
	if len(d.path) == 0 {
		// Files are not allowed at the root.
		return nil, fs.StableAttr{}, syscall.ENOENT
	}
	info, err := db.GetFilesWithTags(d.database, d.path, name)
	if err != nil {
		return nil, fs.StableAttr{}, fuse.ToErrno(err)
	}
	if len(info) > 0 {
		// The file's database ID serves as its inode number, so that the same
		// file seen under different tag directories is recognized as the same
		// kernel inode.
		attr := fs.StableAttr{Mode: syscall.S_IFREG, Ino: fileIno(info[0].Id)}
		return &File{
			fileInfo: info[0],
			storage:  d.storageSystem,
		}, attr, 0
	}
	return nil, fs.StableAttr{}, syscall.ENOENT
}

// Readdir lists all contents of the directory.
func (d *Dir) Readdir(_ context.Context) (fs.DirStream, syscall.Errno) {
	var res []fuse.DirEntry
	tags, err := db.GetCoincidentTags(d.database, d.path, "")
	if err != nil {
		return nil, fuse.ToErrno(err)
	}
	for _, tag := range tags {
		res = append(res, fuse.DirEntry{Mode: syscall.S_IFDIR, Name: tag.Text})
	}

	// TODO: batch files in pseudo-directory if too many to list.
	// For now, only list files outside the root.
	if len(d.path) > 0 {
		files, err := db.GetFilesWithTags(d.database, d.path, "")
		if err != nil {
			return nil, fuse.ToErrno(err)
		}
		for _, file := range files {
			res = append(res, fuse.DirEntry{Mode: syscall.S_IFREG, Name: file.Name, Ino: fileIno(file.Id)})
		}
	}
	return fs.NewListDirStream(res), 0
}

// fillAttrs populates attr with the attributes of the given node. Only the
// permission bits are set; the file type comes from the inode's stable
// attributes.
func fillAttrs(ops fs.InodeEmbedder, attr *fuse.Attr) syscall.Errno {
	switch o := ops.(type) {
	case *File:
		return o.fillAttrs(attr)
	case *Dir:
		dirAttrs(attr)
		return 0
	}
	return syscall.EIO
}

// File is a file in the cotfs filesystem. cotfs files are references to real
// files in the underlying storage system, tagged with one or more tags.
type File struct {
	fs.Inode
	fileInfo metadata.FileInfo
	storage  storage.FileStorage
}

// Getattr describes the file, pulling its metadata from the underlying storage
// system.
func (f *File) Getattr(_ context.Context, _ fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	return f.fillAttrs(&out.Attr)
}

// fillAttrs populates attr with the file's metadata from the underlying
// storage system. Only the permission bits are set; the file type comes from
// the inode's stable attributes.
func (f *File) fillAttrs(attr *fuse.Attr) syscall.Errno {
	stat, err := f.storage.Stat(filepath.Join(f.fileInfo.Path, f.fileInfo.Name))
	if err != nil {
		return fuse.ToErrno(err)
	}
	attr.Size = uint64(stat.Size())
	attr.Mode = uint32(stat.Mode().Perm())
	setOwner(attr)
	setTimes(attr, stat.ModTime(), getCreateTime(stat))
	return 0
}

// setTimes sets the modification and change times on attr. Zero times are
// left unset.
func setTimes(attr *fuse.Attr, mod, change time.Time) {
	if !mod.IsZero() {
		attr.Mtime = uint64(mod.Unix())
		attr.Mtimensec = uint32(mod.Nanosecond())
	}
	if !change.IsZero() {
		attr.Ctime = uint64(change.Unix())
		attr.Ctimensec = uint32(change.Nanosecond())
		setCreateTimes(attr, change)
	}
}

// Open opens the underlying file for reading.
func (f *File) Open(_ context.Context, _ uint32) (fs.FileHandle, uint32, syscall.Errno) {
	r, err := f.storage.Open(filepath.Join(f.fileInfo.Path, f.fileInfo.Name))
	if err != nil {
		return nil, 0, fuse.ToErrno(err)
	}
	return &FileHandle{r: r}, 0, 0
}

// Readlink returns the path of the underlying file this cotfs entry refers
// to.
func (f *File) Readlink(_ context.Context) ([]byte, syscall.Errno) {
	return []byte(filepath.Join(f.fileInfo.Path, f.fileInfo.Name)), 0
}

// FileHandle is an open cotfs file.
type FileHandle struct {
	r storage.File
}

// Read serves a read request from the underlying file, honoring the requested
// offset.
func (fh *FileHandle) Read(_ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := fh.r.ReadAt(dest, off)
	if errors.Is(err, io.EOF) {
		// A short read at the end of the file is not an error.
		err = nil
	}
	if err != nil {
		return nil, fuse.ToErrno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

// Release closes the underlying file.
func (fh *FileHandle) Release(_ context.Context) syscall.Errno {
	return fuse.ToErrno(fh.r.Close())
}

// appendIfNotFound appends newTag to tags unless a tag with the same text is
// already present.
func appendIfNotFound(tags []metadata.TagInfo, newTag metadata.TagInfo) []metadata.TagInfo {
	for _, tag := range tags {
		if tag.Text == newTag.Text {
			return tags
		}
	}
	return append(tags, newTag)
}
