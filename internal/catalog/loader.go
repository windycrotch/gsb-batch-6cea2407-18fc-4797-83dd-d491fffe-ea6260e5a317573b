// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	_ "github.com/glebarez/sqlite"
)

// noLastModifiedDate mirrors the server-wide fallback for tables without a
// lastModified column.
const noLastModifiedDate = "1970-01-01"

// datePrefix matches a leading YYYY-MM-DD date inside a lastModified value.
var datePrefix = func() func(string) string {
	// Kept tiny and dependency-free: extract the first 10 characters when they
	// have the date shape, otherwise return an empty string.
	return func(value string) string {
		if len(value) >= 10 &&
			value[4] == '-' && value[7] == '-' &&
			isDigits(value[:4]) && isDigits(value[5:7]) && isDigits(value[8:10]) {
			return value[:10]
		}
		return ""
	}
}()

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// openSQLite opens a SQLite pack file. The pure-Go driver is used so the
// catalog needs no CGO; packs are fully written before being opened, so a
// plain read-only-by-convention path is sufficient. Idle connections are not
// pooled so the pack file handle is released immediately after reading, which
// also lets subsequent publications replace or delete the file on Windows.
func openSQLite(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(0)
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// listSQLiteTables returns the user tables stored in a SQLite pack file,
// excluding SQLite-internal tables.
func listSQLiteTables(db *sql.DB) ([]string, error) {
	rows, err := db.Query(
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name",
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	return tables, rows.Err()
}

// tableSchema returns the column names and declared types of a table.
func tableSchema(db *sql.DB, table string) (map[string]string, []string, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%q)", table))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	schema := map[string]string{}
	columns := []string{}
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, nil, err
		}
		schema[name] = strings.ToUpper(typ)
		columns = append(columns, name)
	}
	return schema, columns, rows.Err()
}

// tableRows reads all rows of a table as column/value maps. Byte slices are
// converted to strings so JSON encoding stays stable.
func tableRows(db *sql.DB, table string, columns []string) ([]map[string]any, error) {
	query := fmt.Sprintf("SELECT * FROM %q", table)
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := []map[string]any{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}

		row := map[string]any{}
		for i, col := range columns {
			switch value := values[i].(type) {
			case nil:
				row[col] = nil
			case []byte:
				row[col] = string(value)
			default:
				row[col] = value
			}
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// maxLastModified returns the maximum lastModified value of a table, or the
// fallback date when the column is absent or holds no usable date.
func maxLastModified(db *sql.DB, table string) (string, error) {
	schema, _, err := tableSchema(db, table)
	if err != nil {
		return "", err
	}
	if _, ok := schema["lastModified"]; !ok {
		return noLastModifiedDate, nil
	}

	var value sql.NullString
	err = db.QueryRow(
		fmt.Sprintf("SELECT COALESCE(MAX(lastModified), %q) FROM %q", noLastModifiedDate, table),
	).Scan(&value)
	if err != nil {
		return noLastModifiedDate, nil
	}
	if !value.Valid || value.String == "" {
		return noLastModifiedDate, nil
	}
	return value.String, nil
}

// latestDate returns the most recent YYYY-MM-DD date among last modified values.
func latestDate(versions map[string]string) string {
	latest := ""
	for _, value := range versions {
		date := datePrefix(value)
		if date == "" || date == noLastModifiedDate {
			continue
		}
		if date > latest {
			latest = date
		}
	}
	return latest
}

// buildLanguageSnapshot reads one pack file and constructs its immutable
// language snapshot. The pack file name supplies the canonical language code.
func buildLanguageSnapshot(packPath, packFile string) (*LanguageSnapshot, error) {
	code := codeFromPackFile(packFile)
	if code == "" {
		return nil, fmt.Errorf("pack file %q does not match the <LL>LanguageData.sqlite naming", packFile)
	}

	db, err := openSQLite(packPath)
	if err != nil {
		return nil, fmt.Errorf("opening pack %s: %w", packFile, err)
	}
	defer db.Close()

	tables, err := listSQLiteTables(db)
	if err != nil {
		return nil, fmt.Errorf("listing tables in %s: %w", packFile, err)
	}

	snapshot := &LanguageSnapshot{
		Code:     code,
		PackFile: packFile,
		Tables:   map[string]TableData{},
		Versions: map[string]string{},
	}

	for _, table := range tables {
		dataType := strings.ToLower(table)

		schema, columns, err := tableSchema(db, table)
		if err != nil {
			return nil, fmt.Errorf("reading schema of %s.%s: %w", packFile, table, err)
		}

		rows, err := tableRows(db, table, columns)
		if err != nil {
			return nil, fmt.Errorf("reading rows of %s.%s: %w", packFile, table, err)
		}

		snapshot.Tables[dataType] = TableData{Schema: schema, Rows: rows}
		snapshot.DataTypes = append(snapshot.DataTypes, dataType)

		lastModified, err := maxLastModified(db, table)
		if err != nil {
			return nil, fmt.Errorf("reading version of %s.%s: %w", packFile, table, err)
		}
		snapshot.Versions[dataType+"_last_modified"] = lastModified
	}

	sort.Strings(snapshot.DataTypes)
	snapshot.UpdatedAt = latestDate(snapshot.Versions)

	return snapshot, nil
}

// loadSnapshotFromDir reads every language pack in a snapshot directory and
// assembles the full snapshot, attaching dir as its on-disk location.
func loadSnapshotFromDir(dir, id, publishedAt string) (*Snapshot, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading snapshot directory %s: %w", dir, err)
	}

	snapshot := &Snapshot{
		ID:          id,
		PublishedAt: publishedAt,
		Languages:   map[string]*LanguageSnapshot{},
		dir:         dir,
	}

	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, packSuffix) || codeFromPackFile(name) == "" {
			continue
		}

		lang, err := buildLanguageSnapshot(filepath.Join(dir, name), name)
		if err != nil {
			return nil, err
		}
		if seen[lang.Code] {
			return nil, fmt.Errorf("duplicate language pack for code %q in %s", lang.Code, dir)
		}
		seen[lang.Code] = true
		snapshot.Languages[lang.Code] = lang
		snapshot.Codes = append(snapshot.Codes, lang.Code)
	}

	sort.Strings(snapshot.Codes)
	return snapshot, nil
}
