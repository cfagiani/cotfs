Co-Occurring Tag File System (cotfs)
-----------------------------------

# Overview
This is a simple FUSE file system that uses tags to organize files. When browsing the filesystem, tags are treated
as directories. Within a directory, any tag that co-occurs with the tag represented by the current directory are listed
as sub-directories. Files listed within a directory have ALL of the tags denoted by the path. The order of the tags
does not matter.

For instance, a file with the following tags: photo, landscape, travel
could be accessed at any of the below paths:
```
/photo/landscape/travel/
/photo/travel/landscape/
/travel/photo/landscape
/travel/landscape/photo
/landscape/travel/photo
/landscape/photo/travel/
/landscape/photo
/landscape/travel
/photo/landscape
/photo/travel
/travel/photo
/travel/landscape
/travel
/photo
/landscape
```

### Semantics

This filesystem is metadata-only. You cannot directly create a file in the filesystem. Instead, create your file(s)
elsewhere and create links in the desired tag-based directory structure.

* mkdir - create tag
* rmdir - remove tag
* rm - removes the current tag (current directory) from the file
* ln - Applies all the tags corresponding to the destination directory to the file in the target. If the target lies
outside the cotfs filesystem, a new record will be created

NOTE: mv and cp are not supported.

## Prerequisites

* Go 1.23+
* A C compiler (gcc or clang); the SQLite driver uses cgo
* FUSE support for your platform:
  * macOS: [macFUSE](https://macfuse.github.io/) (fuse-t also works)
  * Linux: kernel FUSE support, which is built into most distributions

NOTE: Windows is not supported; path handling assumes POSIX semantics.

## Building

```
make build     # build everything
make install   # install the binaries into $GOBIN
make test      # run the tests (with race detection and coverage)
make vet       # run go vet
make format    # format the code with gofmt
```

## Usage

### cotfs

```
cotfs <metadataFile> <mountPoint>
```

### cotfs-indexer

`cotfs-indexer` scans existing directories and adds any files it finds to the metadata database, inferring tags from
file extensions:

```
cotfs-indexer [-config rules.json] [-scanDir dir]... <metadataFile>
```

`-scanDir` can be repeated; scans run concurrently against a shared database. The optional `-config` file is a JSON
object mapping file extensions to lists of tags, for example:

```json
{
  ".jpg": ["media", "image"],
  ".pdf": ["document"]
}
```

Files with unmapped extensions receive the "uncategorized" tag.

## Possible Enhancements
* support for indexing remote filesystems (google drive/photos, dropbox, s3)
* pre-create "top-level" tags to keep directory listing reasonable? Other alternative would be some sort of grouping pseudo-tag(s)