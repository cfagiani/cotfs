// Package indexer scans the underlying filesystem and adds discovered files
// to the cotfs metadata database, inferring tags from file extensions.
package indexer

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/cfagiani/cotfs/internal/pkg/db"
	"github.com/cfagiani/cotfs/internal/pkg/metadata"
)

// defaultTag is the tag applied to files whose extension has no mapping.
const defaultTag = "uncategorized"

// DefaultExtensionToTagMap maps file extensions to the tags applied to files
// with that extension. It is used when no configuration file is provided.
//
// TODO: externalize into a configuration file (supported via -config).
var DefaultExtensionToTagMap = map[string][]string{
	".jpg":     {"media", "image"},
	".jpeg":    {"media", "image"},
	".bmp":     {"media", "image"},
	".png":     {"media", "image"},
	".gif":     {"media", "image"},
	".tiff":    {"media", "image"},
	".tif":     {"media", "image"},
	".ico":     {"media", "image"},
	".svg":     {"media", "image"},
	".psd":     {"media", "image"},
	".odt":     {"document"},
	".rtf":     {"document"},
	".doc":     {"document"},
	".docx":    {"document"},
	".pages":   {"document"},
	".md":      {"document"},
	".ps":      {"document"},
	".eml":     {"document", "email"},
	".ppt":     {"document", "presentation"},
	".pptx":    {"document", "presentation"},
	".key":     {"document", "presentation"},
	".xls":     {"document", "spreadsheet"},
	".xlsx":    {"document", "spreadsheet"},
	".xlsm":    {"document", "spreadsheet"},
	".csv":     {"document", "spreadsheet"},
	".numbers": {"document", "spreadsheet"},
	".ods":     {"document", "spreadsheet"},
	".txt":     {"document"},
	".pdf":     {"document"},
	".mp3":     {"media", "audio"},
	".wav":     {"media", "audio"},
	".wma":     {"media", "audio"},
	".cda":     {"media", "audio"},
	".mov":     {"media", "video"},
	".wmv":     {"media", "video"},
	".mp4":     {"media", "video"},
	".avi":     {"media", "video"},
	".flv":     {"media", "video"},
	".h264":    {"media", "video"},
	".mpg":     {"media", "video"},
	".mpeg":    {"media", "video"},
	".zip":     {"archive"},
	".tar":     {"archive"},
	".gz":      {"archive"},
	".tgz":     {"archive"},
	".7z":      {"archive"},
	".rar":     {"archive"},
	".dmg":     {"archive"},
	".java":    {"code", "java"},
	".xml":     {"code", "xml"},
	".css":     {"code", "css", "web"},
	".html":    {"code", "html", "web"},
	".htm":     {"code", "html", "web"},
	".sh":      {"code", "scripts"},
	".py":      {"code", "python"},
	".go":      {"code", "go"},
	".sql":     {"code", "sql"},
	".json":    {"code", "json"},
	".js":      {"code", "javascript", "web"},
}

// IndexPath indexes a single path, adding any files found to the given
// metadata database. The extensionToTagMap controls which tags are applied
// based on file extension; see DefaultExtensionToTagMap.
func IndexPath(database *sql.DB, pathToIndex string, extensionToTagMap map[string][]string) error {
	tagCache, err := initTagCache(database, extensionToTagMap)
	if err != nil {
		return err
	}
	// TODO: if we support other kinds of paths (e.g. Google Drive, S3),
	// detect the scheme and dispatch here.
	return indexLocalDirectory(database, pathToIndex, tagCache)
}

// LoadTagRules reads an extension-to-tags mapping from a JSON configuration
// file of the form {"<extension>": ["<tag>", ...], ...}.
func LoadTagRules(path string) (map[string][]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rules map[string][]string
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	if len(rules) == 0 {
		return nil, fmt.Errorf("%s: no extension-to-tag rules defined", path)
	}
	return rules, nil
}

// indexLocalDirectory recursively indexes a local directory. Any files
// discovered are added to the metadata database.
func indexLocalDirectory(database *sql.DB, pathToIndex string, tagCache map[string][]metadata.TagInfo) error {
	return filepath.WalkDir(pathToIndex, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Skip entries we cannot read (e.g. permission denied) but keep
			// going with the rest of the tree.
			log.Printf("skipping %s: %v", path, err)
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			// TODO: maybe create tags for some of the subdirs?
			return nil
		}
		// Skip files that are already in the database. This is only an
		// optimization; EnsureFileInPath is idempotent, so a race with a
		// concurrent scan of an overlapping directory is harmless.
		existingFile, err := db.FindFileByAbsPath(database, d.Name(), filepath.Dir(path))
		if err != nil {
			return fmt.Errorf("looking up %s: %w", path, err)
		}
		if existingFile.Id != metadata.UnknownFile.Id {
			return nil
		}
		tags := inferTagsFromFile(path, tagCache)
		if _, err := db.EnsureFileInPath(database, d.Name(), filepath.Dir(path), tags); err != nil {
			return fmt.Errorf("indexing %s: %w", path, err)
		}
		return nil
	})
}

// initTagCache converts the tag names in extensionToTagMap to TagInfo
// objects by looking them up in the database.
func initTagCache(database *sql.DB, extensionToTagMap map[string][]string) (map[string][]metadata.TagInfo, error) {
	tagCache := make(map[string][]metadata.TagInfo)
	for extension, tagNames := range extensionToTagMap {
		tags := make([]metadata.TagInfo, len(tagNames))
		for i, tagName := range tagNames {
			// The db supports returning an existing tag, so we can call
			// AddTag blindly. Only the tags resolved so far may be passed as
			// context; later entries are still zero values.
			tag, err := db.AddTag(database, tagName, tags[:i])
			if err != nil {
				return nil, fmt.Errorf("adding tag %q: %w", tagName, err)
			}
			tags[i] = tag
		}
		tagCache[extension] = tags
	}
	defaultInfo, err := db.AddTag(database, defaultTag, nil)
	if err != nil {
		return nil, fmt.Errorf("adding default tag: %w", err)
	}
	tagCache[defaultTag] = []metadata.TagInfo{defaultInfo}
	return tagCache, nil
}

// inferTagsFromFile infers the tags to apply to a file based on its name and
// path, using the tagCache to map file extensions to sets of TagInfo.
func inferTagsFromFile(path string, tagCache map[string][]metadata.TagInfo) []metadata.TagInfo {
	if tags, ok := tagCache[strings.ToLower(filepath.Ext(path))]; ok {
		return tags
	}
	return tagCache[defaultTag]
}
