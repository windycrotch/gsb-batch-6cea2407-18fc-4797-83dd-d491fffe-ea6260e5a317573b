// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writePack(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	db, err := sql.Open("sqlite", filepath.Join(dir, "ENLanguageData.sqlite"))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	_, err = db.Exec("CREATE TABLE nouns (noun TEXT, lastModified TEXT)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO nouns VALUES ('book', '2026-10-20')")
	require.NoError(t, err)
	_, err = db.Exec("CREATE TABLE verbs (verb TEXT, lastModified TEXT)")
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO verbs VALUES ('run', '2026-10-18')")
	require.NoError(t, err)
}

func TestRun_PublishesSuccessfully(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "release")
	writePack(t, source)
	catalogDir := filepath.Join(root, "catalog")
	workDir := filepath.Join(root, "work")

	require.NoError(t, run([]string{
		"-id", "2026.12",
		"-source", source,
		"-catalog", catalogDir,
		"-work", workDir,
	}))

	// A second run with the same ID is idempotent and reports reuse via no error.
	require.NoError(t, run([]string{
		"-id", "2026.12",
		"-source", source,
		"-catalog", catalogDir,
		"-work", workDir,
	}))
}

func TestRun_MissingID(t *testing.T) {
	err := run(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "-id flag is required")
}

func TestRun_NoPacks(t *testing.T) {
	root := t.TempDir()
	err := run([]string{
		"-id", "v1",
		"-source", root,
		"-catalog", filepath.Join(root, "catalog"),
		"-work", filepath.Join(root, "work"),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no language packs")
}

func TestRun_BadFlag(t *testing.T) {
	err := run([]string{"--not-a-flag"})
	require.Error(t, err)
}
