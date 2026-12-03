// SPDX-License-Identifier: GPL-3.0-or-later

package publish

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/glebarez/sqlite"
	"github.com/scribe-org/scribe-server/internal/catalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writePack(t *testing.T, dir, name string, statements ...string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	db, err := sql.Open("sqlite", filepath.Join(dir, name))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	for _, stmt := range statements {
		_, err := db.Exec(stmt)
		require.NoError(t, err)
	}
}

func releaseDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writePack(t, dir, "ENLanguageData.sqlite",
		"CREATE TABLE nouns (noun TEXT, lastModified TEXT)",
		"INSERT INTO nouns VALUES ('book', '2026-10-20')",
		"CREATE TABLE verbs (verb TEXT, lastModified TEXT)",
		"INSERT INTO verbs VALUES ('run', '2026-10-18')",
	)
	return dir
}

func newOrchestrator(t *testing.T) (*Orchestrator, *catalog.Store) {
	t.Helper()
	root := t.TempDir()
	store := catalog.NewStore(filepath.Join(root, "catalog"))
	return NewOrchestrator(store, filepath.Join(root, "work")), store
}

func TestOrchestrator_PublishSuccess(t *testing.T) {
	orchestrator, store := newOrchestrator(t)

	result, err := orchestrator.Publish(context.Background(), Release{
		ID:        "2026.12",
		SourceDir: releaseDir(t),
	})
	require.NoError(t, err)
	assert.Equal(t, "2026.12", result.SnapshotID)
	assert.Equal(t, []string{"en"}, result.Codes)
	assert.Equal(t, []string{"ENLanguageData.sqlite"}, result.PackFiles)
	assert.False(t, result.Reused)

	snapshot := store.Current()
	require.NotNil(t, snapshot)
	assert.True(t, snapshot.HasLanguage("en"))

	// The orchestrator staging directory is cleaned up after success.
	entries, err := os.ReadDir(filepath.Dir(orchestrator.workRoot))
	require.NoError(t, err)
	for _, entry := range entries {
		assert.NotContains(t, entry.Name(), "staging-")
	}
}

func TestOrchestrator_FailureKeepsPreviousSnapshot(t *testing.T) {
	orchestrator, store := newOrchestrator(t)

	first, err := orchestrator.Publish(context.Background(), Release{ID: "v1", SourceDir: releaseDir(t)})
	require.NoError(t, err)

	// A release whose pack is unreadable as SQLite fails publication.
	broken := t.TempDir()
	writePack(t, broken, "FRLanguageData.sqlite", "CREATE TABLE nouns (noun TEXT)")
	require.NoError(t, os.WriteFile(filepath.Join(broken, "FRLanguageData.sqlite"),
		[]byte("corrupt"), 0o600))

	result, err := orchestrator.Publish(context.Background(), Release{ID: "v2", SourceDir: broken})
	require.Error(t, err)
	assert.Nil(t, result)
	assert.Equal(t, first.SnapshotID, store.Current().ID)
	assert.True(t, store.Current().HasLanguage("en"))
}

func TestOrchestrator_RepeatedPublishIsNoop(t *testing.T) {
	orchestrator, store := newOrchestrator(t)

	first, err := orchestrator.Publish(context.Background(), Release{ID: "v1", SourceDir: releaseDir(t)})
	require.NoError(t, err)

	second, err := orchestrator.Publish(context.Background(), Release{ID: "v1", SourceDir: releaseDir(t)})
	require.NoError(t, err)
	assert.True(t, second.Reused)
	assert.Same(t, store.Current(), store.Current())
	assert.Equal(t, first.SnapshotID, second.SnapshotID)
}

func TestOrchestrator_Cancellation(t *testing.T) {
	orchestrator, store := newOrchestrator(t)
	_, err := orchestrator.Publish(context.Background(), Release{ID: "v1", SourceDir: releaseDir(t)})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = orchestrator.Publish(ctx, Release{ID: "v2", SourceDir: releaseDir(t)})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "v1", store.Current().ID)
}

func TestOrchestrator_NoPacks(t *testing.T) {
	orchestrator, _ := newOrchestrator(t)

	_, err := orchestrator.Publish(context.Background(), Release{
		ID:        "v-empty",
		SourceDir: t.TempDir(),
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrNothingToPublish))
}

func TestOrchestrator_IgnoresNonLanguagePacks(t *testing.T) {
	orchestrator, _ := newOrchestrator(t)
	dir := releaseDir(t)
	// A translation pack does not match the <LL>LanguageData.sqlite pattern and
	// must not be treated as a language.
	writePack(t, dir, "TranslationData.sqlite",
		"CREATE TABLE bn_translations_from_de (word TEXT)",
	)

	result, err := orchestrator.Publish(context.Background(), Release{ID: "v1", SourceDir: dir})
	require.NoError(t, err)
	assert.Equal(t, []string{"en"}, result.Codes)
	assert.Equal(t, []string{"ENLanguageData.sqlite"}, result.PackFiles)
}
