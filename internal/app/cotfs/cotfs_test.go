package cotfs

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v3/fs"
	"github.com/hanwen/go-fuse/v3/fuse"

	"github.com/cfagiani/cotfs/internal/pkg/db"
	"github.com/cfagiani/cotfs/internal/pkg/metadata"
	"github.com/cfagiani/cotfs/internal/pkg/storage"
)

var fileName = "myfile"
var fileNameWithExt = "yourfile.exe"
var threeTag = []metadata.TagInfo{
	{Text: "abc"},
	{Text: "def"},
	{Text: "ghi"},
}
var testMount = fmt.Sprintf("%cmymnt%ctmp", os.PathSeparator, os.PathSeparator)
var testContent = "file contents"

// Verifies the root directory is constructed with all required fields.
func TestFS_Root(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	dir := newRootDir(metaDb, testMount, storageSys)
	if dir == nil {
		t.Fatal("Could not get filesystem root")
	}
	if dir.database == nil {
		t.Error("Database not pushed down into root node")
	}
	if dir.mountPoint != testMount {
		t.Error("Mount point not pushed down into root node")
	}
	if dir.storageSystem == nil {
		t.Error("Storage subsystem not pushed down into root node")
	}
	if dir.path != nil {
		t.Errorf("Expected nil for path of root node but got array of length %d", len(dir.path))
	}
}

// Verifies Readdir returns a list of directory contents.
func TestDir_ReadDirAll(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 3, 3)
	// tag some files

	oneTagFile, _ := db.EnsureFileInPath(metaDb, "one", "path1", []metadata.TagInfo{tags[0][1]})
	twoTagFile, _ := db.EnsureFileInPath(metaDb, "one", "path2", []metadata.TagInfo{tags[0][1], tags[1][1]})
	conditions := []struct {
		path          []metadata.TagInfo
		expectedDirs  []metadata.TagInfo
		expectedFiles []metadata.FileInfo
	}{
		{nil, flatten(tags), nil}, // top-level directory
		{[]metadata.TagInfo{tags[0][0]}, []metadata.TagInfo{tags[1][0], tags[2][0]}, nil},
		{[]metadata.TagInfo{tags[0][1]}, []metadata.TagInfo{tags[1][1], tags[2][1]}, []metadata.FileInfo{oneTagFile, twoTagFile}},
		{[]metadata.TagInfo{tags[0][1], tags[1][1]}, []metadata.TagInfo{tags[2][1]}, []metadata.FileInfo{twoTagFile}},
		{[]metadata.TagInfo{tags[0][0], tags[1][0], tags[2][0]}, nil, nil},
	}

	for _, condition := range conditions {
		// create the Directory
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}
		stream, errno := dir.Readdir(nil)
		if errno != 0 {
			t.Errorf("Could not read directory: %v", errno)
		} else {
			fileCount := 0
			dirCount := 0
			for stream.HasNext() {
				entry, errno := stream.Next()
				if errno != 0 {
					t.Errorf("Could not read directory entry: %v", errno)
					break
				}
				if entry.Mode&syscall.S_IFMT == syscall.S_IFDIR {
					dirCount++
					// make sure it's in the expected list
					if !containsDir(entry, condition.expectedDirs) {
						t.Errorf("Found unexpected directory %s", entry.Name)
					}
				} else {
					fileCount++
					if !containsFile(entry, condition.expectedFiles) {
						t.Errorf("Found unexpected file %s", entry.Name)
					}
				}
			}
			stream.Close()
			if fileCount != len(condition.expectedFiles) {
				t.Errorf("Expected %d files but found %d", len(condition.expectedFiles), fileCount)
			}
			if dirCount != len(condition.expectedDirs) {
				t.Errorf("Expected %d dirs but found %d", len(condition.expectedDirs), dirCount)
			}
		}
	}
}

// Verifies we can lookup directory entries by name.
func TestDir_Lookup(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 3, 3)
	file1, _ := db.EnsureFileInPath(metaDb, "fileInPath", "path1", []metadata.TagInfo{tags[0][1]})
	conditions := []struct {
		name         string
		path         []metadata.TagInfo
		expectedNode fs.InodeEmbedder
	}{
		{file1.Name, []metadata.TagInfo{tags[0][1]}, &File{fileInfo: file1}},
		{file1.Name, nil, nil},
		{file1.Name, []metadata.TagInfo{tags[0][1], tags[1][1], tags[2][1]}, nil},
		{"notThere", []metadata.TagInfo{tags[0][1]}, nil},
		{tags[1][1].Text, []metadata.TagInfo{tags[0][1]}, &Dir{path: []metadata.TagInfo{tags[0][1], tags[1][1]}}},
	}

	for _, condition := range conditions {
		// create the Directory
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}
		node, attr, errno := dir.lookupEntry(condition.name)

		if condition.expectedNode == nil {
			if node != nil || errno != syscall.ENOENT {
				t.Errorf("Expected lookup of %s to give ENOENT error", condition.name)
			}
			continue
		}
		if errno != 0 {
			t.Errorf("Unexpected error looking up %s: %v", condition.name, errno)
			continue
		}
		switch n := node.(type) {
		case *File:
			// verify the required fields get populated
			if n.storage == nil {
				t.Error("Storage member of file struct was nil")
			}
			// if it's a file, check the file matches the info
			expectedFile, ok := condition.expectedNode.(*File)
			if !ok {
				t.Error("Got a file node but didn't expect one")
			}
			if expectedFile.fileInfo.Name != n.fileInfo.Name {
				t.Errorf("Expected lookup to find %s but got %s", expectedFile.fileInfo.Name, n.fileInfo.Name)
			}
			if attr.Mode&syscall.S_IFMT != syscall.S_IFREG {
				t.Errorf("Expected file to have a regular-file stable attr but got %o", attr.Mode)
			}
			if attr.Ino != fileIno(file1.Id) {
				t.Errorf("Expected file inode %d but got %d", fileIno(file1.Id), attr.Ino)
			}
		case *Dir:
			if n.storageSystem == nil || n.database == nil || n.path == nil {
				t.Error("Dir structure contained nil fields")
			}
			if n.mountPoint != testMount {
				t.Errorf("Expected dir to have %s as mountPoint but found %s", testMount, n.mountPoint)
			}
			if attr.Mode&syscall.S_IFMT != syscall.S_IFDIR {
				t.Errorf("Expected dir to have a directory stable attr but got %o", attr.Mode)
			}
			expectedDir, ok := condition.expectedNode.(*Dir)
			if !ok {
				t.Error("Got a dir node but didn't expect one")
				continue
			}
			if len(n.path) != len(expectedDir.path) {
				t.Errorf("Expected dir to have path of length %d but found %d", len(expectedDir.path), len(n.path))
			} else {
				for _, expectedTag := range expectedDir.path {
					found := false
					for _, foundTag := range n.path {
						if foundTag.Id == expectedTag.Id {
							found = true
							break
						}
					}
					if !found {
						t.Errorf("The tag %s was missing in the dir path", expectedTag.Text)
					}
				}
			}
		default:
			t.Errorf("Unexpected node type %T", node)
		}
	}
}

// Verifies mkdir creates tags
func TestDir_Mkdir(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 1, 1)
	conditions := []struct {
		name string
		path []metadata.TagInfo
	}{
		{"topLevelTag", nil},
		{"nestedTag", tags[0]},
		{tags[0][0].Text, tags[0]},
	}
	for _, condition := range conditions {
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}
		node, errno := dir.mkdirEntry(condition.name)
		if errno != 0 {
			t.Errorf("Could not mkdir: %v", errno)
		} else {
			dirNode, ok := node.(*Dir)
			if !ok {
				t.Error("Could not convert returned node to Dir")
			} else {
				if dirNode.mountPoint != testMount || dirNode.database == nil || dirNode.storageSystem == nil {
					t.Error("Required fields of dir not populated")
				}
				// path should contain the name we created
				found := false
				for _, tag := range dirNode.path {
					if tag.Text == condition.name {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("Dir returned from mkdir should include %s", condition.name)
				}
			}
		}
	}
}

// Verifies remove handles tags correctly
func TestDir_RemoveTag(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 3, 3)
	db.EnsureFileInPath(metaDb, "singleTagFile", "path1", []metadata.TagInfo{tags[0][0]})
	db.EnsureFileInPath(metaDb, "multiTagFile", "path2", []metadata.TagInfo{tags[0][0], tags[1][1]})
	conditions := []struct {
		path           []metadata.TagInfo
		name           string
		expectedResult syscall.Errno
	}{
		{nil, tags[0][0].Text, errNotEmpty},
		{nil, tags[0][1].Text, 0},
		{[]metadata.TagInfo{tags[0][2]}, tags[1][2].Text, 0},
		{[]metadata.TagInfo{tags[0][2]}, "not there", syscall.ENOENT},
		{nil, "still not there", syscall.ENOENT},
		{nil, tags[1][1].Text, 0},
	}
	var deletedTags []string
	for _, condition := range conditions {
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}
		result := dir.Rmdir(nil, condition.name)
		if result == 0 {
			deletedTags = append(deletedTags, condition.name)
		}
		if result != condition.expectedResult {
			t.Errorf("Unexpected result when attempting to remove %s", condition.name)
		}
	}
	remainingTags, _ := db.GetAllTags(metaDb)
	for _, tag := range remainingTags {
		for _, name := range deletedTags {
			if tag.Text == name {
				t.Errorf("Expected tag %s to have been deleted, but it abides.", name)
			}
		}
	}
}

func TestDir_RemoveFile(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 3, 3)
	file1, _ := db.EnsureFileInPath(metaDb, "singleTagFile", "path1", []metadata.TagInfo{tags[0][0]})
	file2, _ := db.EnsureFileInPath(metaDb, "multiTagFile", "path2", []metadata.TagInfo{tags[0][0], tags[1][1]})
	fileCount := 3
	nameBase := "baseFile"
	for i := 0; i < fileCount; i++ {
		db.EnsureFileInPath(metaDb, fmt.Sprintf("%s%d", nameBase, i), fmt.Sprintf("pathx%d", i), []metadata.TagInfo{tags[0][0]})
	}
	conditions := []struct {
		path           []metadata.TagInfo
		name           string
		expectedResult syscall.Errno
	}{
		{nil, file1.Name, syscall.ENOENT},
		{[]metadata.TagInfo{tags[0][0]}, file1.Name, 0},
		{[]metadata.TagInfo{tags[1][1]}, "notThere", syscall.ENOENT},
		{[]metadata.TagInfo{tags[0][0]}, file2.Name, 0},
		{[]metadata.TagInfo{tags[1][1]}, file2.Name, 0},
		{[]metadata.TagInfo{tags[0][0]}, fmt.Sprintf("%s*", nameBase), 0},
	}
	for _, condition := range conditions {
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}
		result := dir.Unlink(nil, condition.name)
		if result != condition.expectedResult {
			t.Errorf("Unexpected result when attempting to remove %s", condition.name)
		}
	}
	// we should have removed everything; verify that we did
	for i := 0; i < len(tags); i++ {
		for j := 0; j < len(tags[i]); j++ {
			files, err := db.GetFilesWithTags(metaDb, []metadata.TagInfo{tags[i][j]}, "")
			if err != nil {
				t.Errorf("Error while looking for files with tag %s: %v", tags[i][j].Text, err)
			} else {
				if files != nil && len(files) > 0 {
					t.Errorf("Expected tag %s to have 0 files. Found %d", tags[i][j].Text, len(files))
				}
			}

		}
	}
}

// Verifies we can symlink within the filesystem
func TestDir_Symlink(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 3, 3)
	file1, _ := db.EnsureFileInPath(metaDb, "singleTagFile", fmt.Sprintf("%cblah", os.PathSeparator), []metadata.TagInfo{tags[0][0]})
	db.EnsureFileInPath(metaDb, "singleTagFile2", "path2", []metadata.TagInfo{tags[0][0]})
	conditions := []struct {
		path          []metadata.TagInfo
		target        string
		expectedName  string
		expectedError syscall.Errno
	}{
		{nil, fmt.Sprintf("%s%c%s%c%s", testMount, os.PathSeparator, tags[0][0].Text, os.PathSeparator, file1.Name), "", syscall.EPERM},
		{[]metadata.TagInfo{tags[0][1]}, fmt.Sprintf("%s%c%s%c%s*", testMount, os.PathSeparator, tags[0][0].Text, os.PathSeparator, file1.Name), "", syscall.EPERM},
		{[]metadata.TagInfo{tags[0][1]}, fmt.Sprintf("%s%c%s%c%s", testMount, os.PathSeparator, tags[0][0].Text, os.PathSeparator, file1.Name), file1.Name, 0},
		{[]metadata.TagInfo{tags[0][1]}, fmt.Sprintf("%s%c%s%cnotThere", testMount, os.PathSeparator, tags[0][0].Text, os.PathSeparator), "", syscall.ENOENT},
		{[]metadata.TagInfo{tags[0][1]}, fmt.Sprintf("%croot%csomeDIR", os.PathSeparator, os.PathSeparator), "", syscall.EPERM},
		{[]metadata.TagInfo{tags[0][2]}, fmt.Sprintf("%s%c%s", file1.Path, os.PathSeparator, file1.Name), file1.Name, 0},
		{[]metadata.TagInfo{tags[0][2]}, fmt.Sprintf("%croot%cSomeFile", os.PathSeparator, os.PathSeparator), "SomeFile", 0},
	}
	for _, condition := range conditions {
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}

		node, attr, errno := dir.symlinkEntry(condition.target)
		if condition.expectedError != 0 {
			if errno != condition.expectedError {
				t.Errorf("Unexpected error during link %v", errno)
			}
		} else {
			if errno != 0 {
				t.Errorf("Unexpected error during link %v", errno)
				continue
			}
			fileNode, ok := node.(*File)
			if !ok {
				t.Error("Symlink should return a file")
				continue
			}
			if fileNode.fileInfo.Name != condition.expectedName {
				t.Errorf("Expceted file to be named %s but found %s", condition.expectedName, fileNode.fileInfo.Name)
			}
			// New links are presented as symlinks via their stable
			// attributes.
			if attr.Mode&syscall.S_IFMT != syscall.S_IFLNK {
				t.Errorf("Expected new link to have a symlink stable attr but got %o", attr.Mode)
			}
		}
	}
}

// Verifies we can read a file
func TestFile_Open(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	fileInfo := &File{
		fileInfo: metadata.FileInfo{Name: "someName", Path: "somePath"},
		storage:  storageSys,
	}
	fileHandle, _, errno := fileInfo.Open(nil, 0)
	if errno != 0 {
		t.Errorf("Could not open file: %v", errno)
	}
	if fileHandle == nil {
		t.Error("Got a nil file handle from open")
	}

	// ensure that file errors are propagated
	fileInfo = &File{
		fileInfo: metadata.FileInfo{Name: "thisWillERROR"},
		storage:  storageSys,
	}
	_, _, errno = fileInfo.Open(nil, 0)
	if errno == 0 {
		t.Error("Expected an error from Open but did not get one")
	}
}

func TestFileHandle_Read(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	fileInfo := &File{
		fileInfo: metadata.FileInfo{Name: "someName", Path: "somePath"},
		storage:  storageSys,
	}
	sizesToRead := []int{1, 5, 10, len(testContent), len(testContent) + 10}

	for _, size := range sizesToRead {
		fh, _, errno := fileInfo.Open(nil, 0)
		if errno != 0 {
			t.Fatalf("Could not open file: %v", errno)
		}
		fileHandle := fh.(*FileHandle)
		buf := make([]byte, size)
		res, errno := fileHandle.Read(nil, buf, 0)
		if errno != 0 {
			t.Errorf("Unexpected error reading file: %v", errno)
			continue
		}
		data, _ := res.Bytes(buf)

		// Reads that run past the end of the file return only what is left.
		expected := size
		if expected > len(testContent) {
			expected = len(testContent)
		}
		if len(data) != expected {
			t.Errorf("Expected data read to be %d bytes but was %d", expected, len(data))
		}

	}

}

// Verifies that file attributes come from the storage system.
func TestFile_Attr(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	file := &File{
		fileInfo: metadata.FileInfo{Name: "someName", Path: "somePath"},
		storage:  storageSys,
	}
	var out fuse.AttrOut
	if errno := file.Getattr(nil, nil, &out); errno != 0 {
		t.Fatalf("Could not get attributes: %v", errno)
	}
	if out.Attr.Size != uint64(len(testContent)) {
		t.Errorf("Expected size %d but got %d", len(testContent), out.Attr.Size)
	}
	// Only permission bits are reported; the file type comes from the
	// inode's stable attributes.
	if out.Attr.Mode != 0o755 {
		t.Errorf("Expected mode 0o755 but got %v", out.Attr.Mode)
	}
	// Inodes are attributed to the mounting user so that macFUSE's
	// kernel-side permission checks allow them to manage the volume.
	if out.Attr.Uid != uint32(os.Getuid()) || out.Attr.Gid != uint32(os.Getgid()) {
		t.Errorf("Expected inode owner %d:%d but got %d:%d", os.Getuid(), os.Getgid(), out.Attr.Uid, out.Attr.Gid)
	}
}

// Verifies that readlink returns the path of the underlying file.
func TestFile_Readlink(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	file := &File{
		fileInfo: metadata.FileInfo{Name: "someName", Path: "somePath"},
		storage:  storageSys,
	}
	target, errno := file.Readlink(nil)
	if errno != 0 {
		t.Fatalf("Could not read link: %v", errno)
	}
	if expected := filepath.Join("somePath", "someName"); string(target) != expected {
		t.Errorf("Expected readlink to return %s but got %s", expected, string(target))
	}
}

// Verifies that reads honor the requested offset.
func TestFileHandle_ReadAt(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	fileInfo := &File{
		fileInfo: metadata.FileInfo{Name: "someName", Path: "somePath"},
		storage:  storageSys,
	}
	fh, _, errno := fileInfo.Open(nil, 0)
	if errno != 0 {
		t.Fatalf("Could not open file: %v", errno)
	}
	fileHandle := fh.(*FileHandle)

	buf := make([]byte, 5)
	res, errno := fileHandle.Read(nil, buf, 5)
	if errno != 0 {
		t.Fatalf("Unexpected error reading file: %v", errno)
	}
	data, _ := res.Bytes(buf)
	if string(data) != testContent[5:10] {
		t.Errorf("Expected %q but got %q", testContent[5:10], string(data))
	}

	// Reading past the end of the file returns the remaining bytes without
	// an error.
	buf = make([]byte, 100)
	offset := int64(len(testContent)) - 3
	res, errno = fileHandle.Read(nil, buf, offset)
	if errno != 0 {
		t.Fatalf("Unexpected error reading file: %v", errno)
	}
	data, _ = res.Bytes(buf)
	if string(data) != testContent[offset:] {
		t.Errorf("Expected %q but got %q", testContent[offset:], string(data))
	}
}

// Verifies hard-linking works within the filesystem
func TestDir_Link(t *testing.T) {
	metaDb, storageSys := getMockFixtures(t)
	defer metaDb.Close()
	tags := createTags(metaDb, 3, 3)
	file1, _ := db.EnsureFileInPath(metaDb, "singleTagFile", "path1", []metadata.TagInfo{tags[0][0]})
	conditions := []struct {
		path          []metadata.TagInfo
		source        fs.InodeEmbedder
		expectedError syscall.Errno
	}{
		{nil, &File{fileInfo: file1}, syscall.EPERM},
		{nil, &Dir{path: tags[0]}, syscall.EPERM},
		{[]metadata.TagInfo{tags[0][1]}, &Dir{path: tags[0]}, syscall.EPERM},
		{[]metadata.TagInfo{tags[0][1]}, &dummyNode{}, syscall.EPERM},
		{[]metadata.TagInfo{tags[0][1]}, &File{fileInfo: file1}, 0},
	}
	for _, condition := range conditions {
		dir := &Dir{
			database:      metaDb,
			mountPoint:    testMount,
			path:          condition.path,
			storageSystem: storageSys,
		}
		returned, errno := dir.linkEntry(condition.source)
		if condition.expectedError != 0 {
			if errno != condition.expectedError {
				t.Errorf("Unexpected error during link %v", errno)
			}
		} else {
			if errno != 0 {
				t.Errorf("Unexpected error during link %v", errno)
			} else if returned != condition.source {
				t.Error("Expected link to return the same node as source on success")
			}
		}
	}
}

// Tests conversion of path strings that may or may be relative to absolute paths, including those that use relative
// "parent dir" (..) to traverse outside of the mount point.
func TestConvertToAbsolutePath(t *testing.T) {
	conditions := []struct {
		tags     []metadata.TagInfo
		newPath  string
		dirPath  string
		fileName string
	}{
		{ // filename with no extension
			nil,
			fmt.Sprintf("%cabc%cdef%c%s", os.PathSeparator, os.PathSeparator, os.PathSeparator, fileName),
			fmt.Sprintf("%cabc%cdef", os.PathSeparator, os.PathSeparator),
			fileName,
		},
		{ // filename with extension
			nil,
			fmt.Sprintf("%cabc%cdef%c%s", os.PathSeparator, os.PathSeparator,
				os.PathSeparator, fileNameWithExt),
			fmt.Sprintf("%cabc%cdef", os.PathSeparator, os.PathSeparator),
			fileNameWithExt,
		},
		{ // Absolute paths with embedded .. don't get translated since it's already absolute
			nil,
			fmt.Sprintf("%cabc%c..%cdef%c%s", os.PathSeparator, os.PathSeparator,
				os.PathSeparator, os.PathSeparator, fileName),
			fmt.Sprintf("%cdef", os.PathSeparator),
			fileName,
		},
		{ // tags get converted to path rooted at mount point and pre-pended to newPath
			threeTag,
			fmt.Sprintf("xyz%c%s", os.PathSeparator, fileName),
			fmt.Sprintf("%s%cabc%cdef%cghi%cxyz", testMount, os.PathSeparator,
				os.PathSeparator, os.PathSeparator, os.PathSeparator),
			fileName,
		},
		{ // relative paths are evaluated against the tags
			threeTag,
			fmt.Sprintf("..%c%s", os.PathSeparator, fileName),
			fmt.Sprintf("%s%cabc%cdef", testMount, os.PathSeparator, os.PathSeparator),
			fileName,
		},
		{ // relative paths can end up in another filesystem
			threeTag,
			fmt.Sprintf("..%c..%c..%c..%c..%cblerg%c%s", os.PathSeparator, os.PathSeparator,
				os.PathSeparator, os.PathSeparator, os.PathSeparator, os.PathSeparator, fileName),
			fmt.Sprintf("%cblerg", os.PathSeparator),
			fileName,
		},
		{ // ".." beyond the root is clamped instead of panicking
			threeTag,
			strings.Repeat(fmt.Sprintf("..%c", os.PathSeparator), 8) +
				fmt.Sprintf("blerg%c%s", os.PathSeparator, fileName),
			fmt.Sprintf("%cblerg", os.PathSeparator),
			fileName,
		},
	}
	for _, condition := range conditions {
		resultDir, resultFile := convertToAbsolutePath(condition.tags, condition.newPath, testMount)
		if resultDir != condition.dirPath {
			t.Errorf("Expected to convert %s to %s but got %s", condition.newPath, condition.dirPath, resultDir)
		}
		if resultFile != condition.fileName {
			t.Errorf("Expected to extract filename %s from %s but got %s", condition.fileName, condition.newPath, resultFile)
		}
	}
}

// Validates that the appendIfNotFound method does not create duplicates in the array.
func TestAppendIfNotFound(t *testing.T) {
	conditions := []struct {
		tags   []metadata.TagInfo
		newTag metadata.TagInfo
		len    int
	}{
		{
			[]metadata.TagInfo{{Text: "a"}, {Text: "b"}, {Text: "c"}},
			metadata.TagInfo{Text: "d"},
			4,
		},
		{
			[]metadata.TagInfo{{Text: "a"}, {Text: "b"}, {Text: "c"}},
			metadata.TagInfo{Text: "a"},
			3,
		},
		{
			nil,
			metadata.TagInfo{Text: "d"},
			1,
		},
	}
	for _, condition := range conditions {
		result := appendIfNotFound(condition.tags, condition.newTag)
		if len(result) != condition.len {
			t.Errorf("Expected to get %d elements but got %d", condition.len, len(result))
		}
		// if we did append, make sure last element is the one we appended
		if len(result) > len(condition.tags) && result[len(result)-1].Text != condition.newTag.Text {
			t.Errorf("Expected %s to be appended to end but it was not", condition.newTag.Text)
		}

	}
}

func containsDir(entry fuse.DirEntry, dirs []metadata.TagInfo) bool {
	for _, node := range dirs {
		if node.Text == entry.Name {
			return true
		}
	}
	return false
}

func containsFile(entry fuse.DirEntry, files []metadata.FileInfo) bool {
	for _, node := range files {
		if node.Name == entry.Name {
			return true
		}
	}
	return false
}

// dummyNode is a node type that is neither a File nor a Dir.
type dummyNode struct {
	fs.Inode
}

// creates tags tags and their associations
func createTags(database *sql.DB, levels int, tagsPerLevel int) [][]metadata.TagInfo {
	tags := make([][]metadata.TagInfo, levels)
	for i := 0; i < levels; i++ {
		tags[i] = make([]metadata.TagInfo, tagsPerLevel)
		for j := 0; j < tagsPerLevel; j++ {
			var context []metadata.TagInfo
			if i > 0 {
				for k := i - 1; k >= 0; k-- {
					context = append(context, tags[k][j])
				}
			}
			tags[i][j], _ = db.AddTag(database, fmt.Sprintf("tag%d-%d", i, j), context)
		}

	}
	return tags
}

func flatten(tags [][]metadata.TagInfo) []metadata.TagInfo {
	var flattened []metadata.TagInfo
	for _, level := range tags {
		flattened = append(flattened, level...)
	}
	return flattened
}

// Returns an open in-memory database (callers should close when done) and a mocked FileStorage implementation.
func getMockFixtures(t *testing.T) (*sql.DB, storage.FileStorage) {
	database, err := db.Open("file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("Could not open database: %v", err)
	}
	return database, MockFileStorage{}
}

// Mock file storage subsystem. Used only for testing.
type MockFileStorage struct{}

type MockFile struct {
	name string
}

func (MockFileStorage) Open(name string) (storage.File, error) {
	if strings.Contains(name, "ERROR") {
		return nil, errors.New("Generated error")
	}
	return MockFile{}, nil
}

func (MockFileStorage) Stat(name string) (os.FileInfo, error) {
	if strings.Contains(name, "ERROR") {
		return nil, errors.New("Generated error")
	}
	return MockFile{
		name: name,
	}, nil
}

func (f MockFile) Stat() (os.FileInfo, error) {
	return f, nil
}

func (MockFile) Close() error { return nil }

func (MockFile) Read(p []byte) (int, error) {
	n := copy(p, testContent)
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (MockFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= int64(len(testContent)) {
		return 0, io.EOF
	}
	n := copy(p, testContent[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// FileInfo methods
func (MockFile) Size() int64 {
	return int64(len(testContent))
}

func (f MockFile) Name() string {
	return f.name
}

func (f MockFile) Mode() os.FileMode {
	if strings.Contains(f.name, "DIR") {
		return os.ModeDir | 0o755
	}
	return 0o755
}

func (MockFile) ModTime() time.Time {
	return time.Time{}
}

func (f MockFile) IsDir() bool {
	return strings.Contains(f.name, "DIR")
}

func (f MockFile) Sys() any {
	// Not an OS file, so there is no platform-specific stat data.
	return nil
}
