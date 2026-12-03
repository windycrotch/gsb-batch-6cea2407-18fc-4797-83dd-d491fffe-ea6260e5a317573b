// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
)

// writePack creates a SQLite language pack at dir/<LL>LanguageData.sqlite with
// the given tables. Each table spec is "name|create SQL".
func writePack(t *testing.T, dir, fileName string, statements ...string) string {
	t.Helper()

	path := filepath.Join(dir, fileName)
	require.NoError(t, os.MkdirAll(dir, 0o700))

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	for _, statement := range statements {
		_, err := db.Exec(statement)
		require.NoError(t, err)
	}
	return path
}

// writeSamplePacks writes English and French packs covering the statistics data
// types into dir and returns the directory.
func writeSamplePacks(t *testing.T, dir string) {
	t.Helper()

	writePack(t, dir, "ENLanguageData.sqlite",
		"CREATE TABLE nouns (wdLexemeId TEXT, noun TEXT, lastModified TEXT)",
		"INSERT INTO nouns VALUES ('L1', 'book', '2026-10-20'), ('L2', 'cat', '2026-10-21')",
		"CREATE TABLE verbs (wdLexemeId TEXT, verb TEXT, lastModified TEXT)",
		"INSERT INTO verbs VALUES ('L3', 'run', '2026-10-18')",
		"CREATE TABLE profanity (word TEXT, lastModified TEXT)",
		"INSERT INTO profanity VALUES ('damn', '2026-09-01')",
	)

	writePack(t, dir, "FRLanguageData.sqlite",
		"CREATE TABLE nouns (wdLexemeId TEXT, noun TEXT, lastModified TEXT)",
		"INSERT INTO nouns VALUES ('L10', 'livre', '2026-11-01')",
		"CREATE TABLE verbs (wdLexemeId TEXT, verb TEXT, lastModified TEXT)",
		"INSERT INTO verbs VALUES ('L11', 'courir', '2026-11-02')",
		"CREATE TABLE prepositions (word TEXT, lastModified TEXT)",
		"INSERT INTO prepositions VALUES ('à', '2026-11-03')",
	)
}

// newTestStore creates a store rooted in a fresh temporary directory.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), "catalog"))
}

// publishSample is a convenience that publishes writeSamplePacks content under id.
func publishSample(t *testing.T, store *Store, stagingRoot, id string) *Snapshot {
	t.Helper()

	staging := filepath.Join(stagingRoot, "release")
	writeSamplePacks(t, staging)

	snapshot, err := store.Publish(t.Context(), PublishRequest{
		ID:          id,
		PublishedAt: "2026-12-03T00:00:00Z",
		StagingDir:  staging,
	})
	require.NoError(t, err)
	return snapshot
}
