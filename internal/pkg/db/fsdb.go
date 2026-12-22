// Package db provides access to the cotfs metadata database, which stores
// the tags associated with files and the co-occurrence relationships between
// tags.
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/cfagiani/cotfs/internal/pkg/metadata"

	_ "github.com/mattn/go-sqlite3"
)

var ddl = []string{
	"CREATE TABLE IF NOT EXISTS tag(id INTEGER PRIMARY KEY, txt text);",
	"CREATE TABLE IF NOT EXISTS file_md(id INTEGER PRIMARY KEY, name text, path text);",
	"CREATE TABLE IF NOT EXISTS file_tags(fid INTEGER, tid INTEGER, PRIMARY KEY (fid,tid));",
	"CREATE TABLE IF NOT EXISTS tag_assoc(t1 INTEGER, t2 INTEGER, PRIMARY KEY (t1,t2));",
	"CREATE UNIQUE INDEX IF NOT EXISTS tag_idx ON tag(txt);",
}

// Open opens the metadata database at the given path, creating the schema if
// it is not already present.
func Open(filename string) (*sql.DB, error) {
	db, err := sql.Open("sqlite3", filename)
	if err != nil {
		return nil, err
	}
	// SQLite handles concurrent writers poorly. Serializing all access
	// through a single connection avoids SQLITE_BUSY errors within this
	// process; the busy timeout covers other processes sharing the file.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("PRAGMA busy_timeout = 5000"); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("setting busy timeout: %w", err)
	}
	for _, statement := range ddl {
		if _, err := db.Exec(statement); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("applying %q: %w", statement, err)
		}
	}
	return db, nil
}

// GetAllTags lists all tags in the database, ordered by name.
func GetAllTags(db *sql.DB) ([]metadata.TagInfo, error) {
	rows, err := db.Query("SELECT id, txt FROM tag ORDER BY txt ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []metadata.TagInfo
	for rows.Next() {
		var tag metadata.TagInfo
		if err := rows.Scan(&tag.Id, &tag.Text); err != nil {
			return nil, err
		}
		results = append(results, tag)
	}
	return results, rows.Err()
}

// UnassociateTag removes the association record between two tags.
func UnassociateTag(db *sql.DB, tagOne, tagTwo metadata.TagInfo) error {
	_, err := db.Exec("DELETE FROM tag_assoc WHERE t1 = ? AND t2 = ?",
		min(tagOne.Id, tagTwo.Id), max(tagOne.Id, tagTwo.Id))
	return err
}

// DeleteTag removes a tag and all of its associations.
func DeleteTag(db *sql.DB, tag metadata.TagInfo) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op once the commit below succeeds
	if _, err := tx.Exec("DELETE FROM tag_assoc WHERE t1 = ? OR t2 = ?", tag.Id, tag.Id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM tag WHERE id = ?", tag.Id); err != nil {
		return err
	}
	return tx.Commit()
}

// AddTag adds a tag to the database and associates it with every tag in
// tagContext. If the tag already exists, only the associations are updated.
// The tag's ID is returned.
func AddTag(db *sql.DB, newTag string, tagContext []metadata.TagInfo) (metadata.TagInfo, error) {
	tx, err := db.Begin()
	if err != nil {
		return metadata.UnknownTag, err
	}
	defer tx.Rollback() // no-op once the commit below succeeds
	// Inserting with OR IGNORE makes this safe even if another process adds
	// the same tag concurrently; the SELECT below returns the tag's ID either
	// way.
	if _, err := tx.Exec("INSERT OR IGNORE INTO tag (txt) VALUES (?)", newTag); err != nil {
		return metadata.UnknownTag, err
	}
	var tag metadata.TagInfo
	if err := tx.QueryRow("SELECT id, txt FROM tag WHERE txt = ?", newTag).Scan(&tag.Id, &tag.Text); err != nil {
		return metadata.UnknownTag, err
	}
	// Update the co-occurrence table. We enforce t1 < t2 and ignore conflicts
	// so we don't have to check for existing rows first.
	for _, other := range tagContext {
		_, err := tx.Exec("INSERT OR IGNORE INTO tag_assoc VALUES (?, ?)",
			min(other.Id, tag.Id), max(other.Id, tag.Id))
		if err != nil {
			return metadata.UnknownTag, err
		}
	}
	if err := tx.Commit(); err != nil {
		return metadata.UnknownTag, err
	}
	return tag, nil
}

// GetTag looks up a tag by name, returning metadata.UnknownTag if no such
// tag exists.
func GetTag(db *sql.DB, name string) (metadata.TagInfo, error) {
	var info metadata.TagInfo
	err := db.QueryRow("SELECT id, txt FROM tag WHERE txt = ?", name).Scan(&info.Id, &info.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return metadata.UnknownTag, nil
	}
	if err != nil {
		return metadata.UnknownTag, err
	}
	return info, nil
}

// GetCoincidentTag returns the tag record for tagOne if it co-occurs with
// tagTwo, or metadata.UnknownTag otherwise.
func GetCoincidentTag(db *sql.DB, tagOne, tagTwo string) (metadata.TagInfo, error) {
	query := `SELECT id, txt FROM tag WHERE txt = ? AND id IN (
		SELECT ta.t1 FROM tag_assoc ta, tag tt WHERE tt.txt = ? AND tt.id = ta.t2
		UNION
		SELECT ta.t2 FROM tag_assoc ta, tag tt WHERE tt.txt = ? AND tt.id = ta.t1)`
	var info metadata.TagInfo
	err := db.QueryRow(query, tagOne, tagTwo, tagTwo).Scan(&info.Id, &info.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return metadata.UnknownTag, nil
	}
	if err != nil {
		return metadata.UnknownTag, err
	}
	return info, nil
}

// GetCoincidentTags lists all tags that co-occur with ALL of the given tags,
// optionally filtered by name. The name may contain '*' wildcard characters.
// If no tags are given, all tags are returned.
func GetCoincidentTags(db *sql.DB, tags []metadata.TagInfo, name string) ([]metadata.TagInfo, error) {
	if len(tags) == 0 {
		return GetAllTags(db)
	}
	var query strings.Builder
	query.WriteString("SELECT DISTINCT ot.id, ot.txt FROM tag ot WHERE ot.id IN (")
	params := make([]any, 0, len(tags)*2+1)
	for i, tag := range tags {
		if i > 0 {
			query.WriteString(" INTERSECT ")
		}
		query.WriteString("SELECT ta.t1 FROM tag_assoc ta, tag t WHERE t.id = ta.t2 AND t.txt = ?" +
			" UNION " +
			"SELECT ta.t2 FROM tag_assoc ta, tag t WHERE t.id = ta.t1 AND t.txt = ?")
		params = append(params, tag.Text, tag.Text)
	}
	query.WriteString(")")
	if name != "" {
		fmt.Fprintf(&query, " AND ot.txt %s", nameClause(name))
		params = append(params, likeParam(name))
	}
	query.WriteString(" ORDER BY ot.txt ASC")

	rows, err := db.Query(query.String(), params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []metadata.TagInfo
	for rows.Next() {
		var info metadata.TagInfo
		if err := rows.Scan(&info.Id, &info.Text); err != nil {
			return nil, err
		}
		results = append(results, info)
	}
	return results, rows.Err()
}

// TagFile applies all of the given tags to a file, ignoring tags the file
// already has.
func TagFile(db *sql.DB, fileId int64, tags []metadata.TagInfo) error {
	if len(tags) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op once the commit below succeeds
	for _, tag := range tags {
		if _, err := tx.Exec("INSERT OR IGNORE INTO file_tags VALUES (?, ?)", fileId, tag.Id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UntagFile removes a tag from a file identified by file id.
//
// TODO: should we remove the file record if it has no more tags?
func UntagFile(db *sql.DB, fileId int64, tagId int64) error {
	_, err := db.Exec("DELETE FROM file_tags WHERE fid = ? AND tid = ?", fileId, tagId)
	return err
}

// UntagFiles removes the last tag in the given path from every file that has
// all of the tags in the path.
func UntagFiles(db *sql.DB, path []metadata.TagInfo) error {
	files, err := GetFilesWithTags(db, path, "")
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op once the commit below succeeds
	tagId := path[len(path)-1].Id
	for _, file := range files {
		if _, err := tx.Exec("DELETE FROM file_tags WHERE fid = ? AND tid = ?", file.Id, tagId); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// FindFileByAbsPath looks up a file by its name and absolute path in the
// underlying filesystem (not its tag path), returning metadata.UnknownFile
// if no such file is known.
func FindFileByAbsPath(db *sql.DB, name, absPath string) (metadata.FileInfo, error) {
	var info metadata.FileInfo
	err := db.QueryRow("SELECT id, name, path FROM file_md WHERE name = ? AND path = ?", name, absPath).
		Scan(&info.Id, &info.Name, &info.Path)
	if errors.Is(err, sql.ErrNoRows) {
		return metadata.UnknownFile, nil
	}
	if err != nil {
		return metadata.UnknownFile, err
	}
	return info, nil
}

// EnsureFileInPath creates a file record for the given name and absolute
// path if one does not already exist, makes sure the record has all of the
// given tags, and returns the record (new or existing). The existence check,
// the insert, and the tagging all happen within a single transaction, so
// concurrent callers can never create duplicate records for the same path.
func EnsureFileInPath(db *sql.DB, name, absPath string, tagPath []metadata.TagInfo) (metadata.FileInfo, error) {
	tx, err := db.Begin()
	if err != nil {
		return metadata.UnknownFile, err
	}
	defer tx.Rollback() // no-op once the commit below succeeds
	// Insert only if the record is missing. Checking and inserting in the
	// same statement (and transaction) makes this atomic; two concurrent
	// callers for the same path result in exactly one record.
	if _, err := tx.Exec(
		"INSERT INTO file_md (name, path) "+
			"SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM file_md WHERE name = ? AND path = ?)",
		name, absPath, name, absPath); err != nil {
		return metadata.UnknownFile, err
	}
	var info metadata.FileInfo
	err = tx.QueryRow("SELECT id, name, path FROM file_md WHERE name = ? AND path = ?", name, absPath).
		Scan(&info.Id, &info.Name, &info.Path)
	if err != nil {
		return metadata.UnknownFile, err
	}
	for _, tag := range tagPath {
		// OR IGNORE keeps this idempotent: a concurrent caller that tagged
		// the record first is not an error.
		if _, err := tx.Exec("INSERT OR IGNORE INTO file_tags (fid, tid) VALUES (?, ?)", info.Id, tag.Id); err != nil {
			return metadata.UnknownFile, err
		}
	}
	if err := tx.Commit(); err != nil {
		return metadata.UnknownFile, err
	}
	return info, nil
}

// GetFileCountWithSingleTag counts the files that are tagged with only the
// given tag.
func GetFileCountWithSingleTag(db *sql.DB, tag metadata.TagInfo) (int, error) {
	query := `SELECT count(*) FROM (
		SELECT 1 FROM file_tags WHERE fid IN (SELECT fid FROM file_tags WHERE tid = ?)
		GROUP BY fid HAVING count(*) = 1)`
	var count int
	if err := db.QueryRow(query, tag.Id).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// CountFilesWithTag counts the files tagged with the given tag.
func CountFilesWithTag(db *sql.DB, tag metadata.TagInfo) (int, error) {
	var count int
	if err := db.QueryRow("SELECT count(*) FROM file_tags WHERE tid = ?", tag.Id).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// GetFilesWithTags lists the files that have ALL of the given tags,
// optionally filtered by name. The name may contain '*' wildcard characters.
func GetFilesWithTags(db *sql.DB, tags []metadata.TagInfo, name string) ([]metadata.FileInfo, error) {
	if len(tags) == 0 {
		// No tags means the filesystem root, which never contains files.
		return nil, nil
	}
	var query strings.Builder
	query.WriteString("SELECT f.id, f.name, f.path FROM file_md f WHERE")
	params := make([]any, 0, len(tags)+1)
	for i, tag := range tags {
		if i > 0 {
			query.WriteString(" AND")
		}
		query.WriteString(" EXISTS (SELECT 1 FROM file_tags ft, tag t WHERE ft.tid = t.id AND ft.fid = f.id AND t.txt = ?)")
		params = append(params, tag.Text)
	}
	if name != "" {
		fmt.Fprintf(&query, " AND f.name %s", nameClause(name))
		params = append(params, likeParam(name))
	}

	rows, err := db.Query(query.String(), params...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var results []metadata.FileInfo
	for rows.Next() {
		var info metadata.FileInfo
		if err := rows.Scan(&info.Id, &info.Name, &info.Path); err != nil {
			return nil, err
		}
		results = append(results, info)
	}
	return results, rows.Err()
}

// nameClause returns the SQL comparison to use for a name filter. Names
// containing '*' are treated as wildcards; all other names match literally.
func nameClause(name string) string {
	if strings.Contains(name, "*") {
		return "LIKE ? ESCAPE '\\'"
	}
	return "= ?"
}

// likeParam converts a name filter into a query parameter. Wildcard '*'
// characters become SQL wildcards; literal '%' and '_' characters are
// escaped so they only match themselves.
func likeParam(name string) string {
	if !strings.Contains(name, "*") {
		return name
	}
	var b strings.Builder
	for _, r := range name {
		switch r {
		case '*':
			b.WriteByte('%')
		case '%', '_':
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
