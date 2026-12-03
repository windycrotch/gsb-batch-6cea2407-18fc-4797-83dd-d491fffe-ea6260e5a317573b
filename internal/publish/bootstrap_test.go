// SPDX-License-Identifier: GPL-3.0-or-later

package publish

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/scribe-org/scribe-server/internal/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBootstrap_ImportsLegacyPacksOnce(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "packs", "sqlite")
	writePack(t, legacy, "ENLanguageData.sqlite",
		"CREATE TABLE nouns (noun TEXT, lastModified TEXT)",
		"INSERT INTO nouns VALUES ('book', '2026-10-20')",
		"CREATE TABLE verbs (verb TEXT, lastModified TEXT)",
		"INSERT INTO verbs VALUES ('run', '2026-10-18')",
	)

	store := catalog.NewStore(filepath.Join(root, "catalog"))
	work := filepath.Join(root, "work")

	imported, err := Bootstrap(store, work, legacy)
	require.NoError(t, err)
	assert.True(t, imported)
	require.NotNil(t, store.Current())
	assert.Equal(t, BootstrapID, store.Current().ID)
	assert.True(t, store.Current().HasLanguage("en"))

	// A second bootstrap is a no-op once a snapshot exists.
	importedAgain, err := Bootstrap(store, work, legacy)
	require.NoError(t, err)
	assert.False(t, importedAgain)
}

func TestBootstrap_NoLegacyDirectory(t *testing.T) {
	root := t.TempDir()
	store := catalog.NewStore(filepath.Join(root, "catalog"))

	imported, err := Bootstrap(store, filepath.Join(root, "work"), filepath.Join(root, "missing"))
	require.NoError(t, err)
	assert.False(t, imported)
	assert.Nil(t, store.Current())
}

func TestBootstrap_EmptyLegacyDirectory(t *testing.T) {
	root := t.TempDir()
	legacy := t.TempDir()
	// Non-language files are ignored, leaving nothing to import.
	require.NoError(t, os.WriteFile(filepath.Join(legacy, "notes.txt"), []byte("hi"), 0o600))

	store := catalog.NewStore(filepath.Join(root, "catalog"))
	imported, err := Bootstrap(store, filepath.Join(root, "work"), legacy)
	require.NoError(t, err)
	assert.False(t, imported)
	assert.Nil(t, store.Current())
}
