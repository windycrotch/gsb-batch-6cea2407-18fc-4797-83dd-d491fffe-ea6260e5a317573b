// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MARK: Publish Success

func TestStore_PublishSuccess(t *testing.T) {
	store := newTestStore(t)
	snapshot := publishSample(t, store, t.TempDir(), "v1")

	require.NotNil(t, snapshot)
	assert.Equal(t, "v1", snapshot.ID)
	assert.Equal(t, []string{"en", "fr"}, snapshot.Codes)
	assert.Equal(t, []string{"ENLanguageData.sqlite", "FRLanguageData.sqlite"}, snapshot.PackFiles())

	// The active snapshot is the one just published.
	assert.Same(t, snapshot, store.Current())

	en := snapshot.Language("EN") // case-insensitive lookup
	require.NotNil(t, en)
	assert.Equal(t, "en", en.Code) // canonical casing always lowercase
	assert.Equal(t, "ENLanguageData.sqlite", en.PackFile)
	assert.Equal(t, []string{"nouns", "profanity", "verbs"}, en.DataTypes)

	// Table data is fully present and readable.
	table, ok := snapshot.Table("en", "nouns")
	require.True(t, ok)
	assert.Len(t, table.Rows, 2)
	assert.Equal(t, "TEXT", table.Schema["noun"])

	// Versions follow the <dataType>_last_modified contract.
	versions := snapshot.Versions("en")
	assert.Equal(t, "2026-10-21", versions["nouns_last_modified"])
	assert.Equal(t, "2026-10-18", versions["verbs_last_modified"])

	updatedAt, ok := snapshot.UpdatedAt("en")
	require.True(t, ok)
	assert.Equal(t, "2026-10-21", updatedAt)

	// Stats count rows and leave optional data types nil.
	stats := snapshot.Statistics("fr")
	require.NotNil(t, stats)
	require.NotNil(t, stats.Nouns)
	assert.Equal(t, 1, *stats.Nouns)
	require.NotNil(t, stats.Prepositions)
	assert.Equal(t, 1, *stats.Prepositions)
	assert.Nil(t, stats.Profanity)
}

func TestStore_AllEndpointsShareOneSnapshot(t *testing.T) {
	store := newTestStore(t)
	snapshot := publishSample(t, store, t.TempDir(), "v1")

	// Every projection derives from the same snapshot object and agrees on the
	// language set, so the list/data/version/stats/pack views cannot diverge.
	infos := snapshot.LanguageInfos()
	require.Len(t, infos, 2)
	assert.Equal(t, []string{"en", "fr"}, []string{infos[0].Code, infos[1].Code})

	for _, code := range snapshot.CodesList() {
		assert.True(t, snapshot.HasLanguage(code))
		assert.NotEmpty(t, snapshot.PackPath(code))
		assert.NotNil(t, snapshot.Statistics(code))
	}

	allStats := snapshot.AllStatistics()
	assert.Len(t, allStats, 2)

	// A pack listed by the endpoint physically exists in the snapshot dir.
	for _, file := range snapshot.PackFiles() {
		_, err := os.Stat(filepath.Join(snapshot.Dir(), file))
		require.NoError(t, err)
	}
}

// MARK: Case-Insensitive Mapping

func TestStore_CaseInsensitiveCodeMapping(t *testing.T) {
	store := newTestStore(t)
	snapshot := publishSample(t, store, t.TempDir(), "v1")

	for _, requested := range []string{"en", "EN", "En", "eN"} {
		assert.True(t, snapshot.HasLanguage(requested), requested)
		assert.NotNil(t, snapshot.Language(requested), requested)
		// Reported code casing matches the canonical list casing.
		assert.Equal(t, "en", snapshot.Language(requested).Code, requested)
	}

	// The pack file name keeps its on-disk casing while mapping case-insensitively.
	assert.Equal(t, filepath.Join(snapshot.Dir(), "ENLanguageData.sqlite"), snapshot.PackPath("en"))
	assert.Equal(t, filepath.Join(snapshot.Dir(), "ENLanguageData.sqlite"), snapshot.PackPath("EN"))
}

// MARK: Unpublished Language

func TestStore_UnpublishedLanguage(t *testing.T) {
	store := newTestStore(t)
	publishSample(t, store, t.TempDir(), "v1")
	snapshot := store.Current()

	assert.False(t, snapshot.HasLanguage("de"))
	assert.Nil(t, snapshot.Language("de"))
	_, ok := snapshot.Table("de", "nouns")
	assert.False(t, ok)
	assert.Nil(t, snapshot.Versions("de"))
	assert.Nil(t, snapshot.Statistics("de"))
	assert.Empty(t, snapshot.PackPath("de"))

	// An empty store behaves the same way instead of panicking.
	empty := NewStore(filepath.Join(t.TempDir(), "empty"))
	assert.Nil(t, empty.Current())
	assert.False(t, empty.Current().HasLanguage("en"))
}

// MARK: Rollback on Failure

func TestStore_RollbackOnFailure(t *testing.T) {
	store := newTestStore(t)
	first := publishSample(t, store, t.TempDir(), "v1")

	t.Run("broken pack rolls back and keeps the previous snapshot", func(t *testing.T) {
		staging := t.TempDir()
		writeSamplePacks(t, staging)
		// Corrupt one pack so building the new snapshot fails.
		require.NoError(t, os.WriteFile(filepath.Join(staging, "FRLanguageData.sqlite"),
			[]byte("not a database"), 0o600))

		snapshot, err := store.Publish(context.Background(), PublishRequest{
			ID:          "v2-broken",
			PublishedAt: "2026-12-03T00:00:00Z",
			StagingDir:  staging,
		})

		require.Error(t, err)
		assert.Nil(t, snapshot)
		// The previous complete snapshot is still active and usable.
		assert.Same(t, first, store.Current())
		assert.True(t, store.Current().HasLanguage("fr"))

		// No half-published snapshot directory remains.
		entries, err := os.ReadDir(store.snapshotsDir())
		require.NoError(t, err)
		assert.Len(t, entries, 1)
		assert.Equal(t, safeName("v1"), entries[0].Name())
	})

	t.Run("empty staging directory is rejected without changing state", func(t *testing.T) {
		_, err := store.Publish(context.Background(), PublishRequest{
			ID:          "v3-empty",
			PublishedAt: "2026-12-03T00:00:00Z",
			StagingDir:  t.TempDir(),
		})
		require.Error(t, err)
		assert.Same(t, first, store.Current())
	})
}

// MARK: Cancellation

func TestStore_CancelledPublishRollsBack(t *testing.T) {
	store := newTestStore(t)
	first := publishSample(t, store, t.TempDir(), "v1")

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already cancelled before publish starts

	staging := t.TempDir()
	writeSamplePacks(t, staging)

	snapshot, err := store.Publish(ctx, PublishRequest{
		ID:          "v2-cancelled",
		PublishedAt: "2026-12-03T00:00:00Z",
		StagingDir:  staging,
	})

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, snapshot)
	assert.Same(t, first, store.Current())

	// The cancelled snapshot directory and staging area are cleaned up.
	_, statErr := os.Stat(filepath.Join(store.snapshotsDir(), safeName("v2-cancelled")))
	assert.True(t, errors.Is(statErr, os.ErrNotExist))
}

// MARK: Idempotent Republish

func TestStore_RepeatedPublishIsIdempotent(t *testing.T) {
	store := newTestStore(t)
	first := publishSample(t, store, t.TempDir(), "v1")
	firstDir := first.Dir()

	// Publishing the same ID again must not create another snapshot entry or
	// duplicate language rows.
	second := publishSample(t, store, t.TempDir(), "v1")
	assert.Same(t, first, second)

	entries, err := os.ReadDir(store.snapshotsDir())
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.Equal(t, firstDir, store.Current().Dir())

	// Languages remain unique.
	assert.Len(t, store.Current().Codes, 2)
}

// MARK: Reader Pinning

func TestStore_AcquireKeepsSupersededSnapshotUsable(t *testing.T) {
	store := newTestStore(t)
	first := publishSample(t, store, t.TempDir(), "v1")

	// A reader pins v1 before the replacement happens.
	pinned, release := store.Acquire()
	require.NotNil(t, pinned)
	assert.Same(t, first, pinned)

	// Publish v2 while the reader still holds v1.
	second := publishSample(t, store, t.TempDir(), "v2")
	assert.Same(t, second, store.Current())

	// The pinned v1 directory and packs remain readable despite the replacement.
	_, err := os.Stat(pinned.PackPath("en"))
	require.NoError(t, err)
	assert.True(t, pinned.HasLanguage("fr"))

	// v2 is active and independent.
	assert.True(t, store.Current().HasLanguage("en"))

	// Only after the reader releases is the v1 directory reclaimed.
	release()
	_, err = os.Stat(first.Dir())
	assert.True(t, errors.Is(err, os.ErrNotExist))
	_, err = os.Stat(second.Dir())
	require.NoError(t, err)
}

func TestStore_AcquireWithoutSnapshot(t *testing.T) {
	store := newTestStore(t)

	snapshot, release := store.Acquire()
	assert.Nil(t, snapshot)
	assert.NotPanics(t, func() { release() })
}

// MARK: Replacement Cleans Up Old Packs

func TestStore_NewVersionCleansOldSnapshot(t *testing.T) {
	store := newTestStore(t)
	first := publishSample(t, store, t.TempDir(), "v1")
	oldDir := first.Dir()

	second := publishSample(t, store, t.TempDir(), "v2")
	assert.NotEqual(t, oldDir, second.Dir())

	// The old snapshot directory is removed after the switch.
	_, err := os.Stat(oldDir)
	assert.True(t, errors.Is(err, os.ErrNotExist))

	// Only the new snapshot remains.
	entries, err := os.ReadDir(store.snapshotsDir())
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.Equal(t, safeName("v2"), entries[0].Name())

	// No temporary files are left behind.
	tmpFiles, err := filepath.Glob(filepath.Join(store.root, "*.tmp"))
	require.NoError(t, err)
	assert.Empty(t, tmpFiles)
}

// MARK: Persistence

func TestStore_LoadRestoresSnapshot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "catalog")
	store := NewStore(root)
	publishSample(t, store, t.TempDir(), "v1")

	// A fresh store over the same root restores the active snapshot.
	reloaded := NewStore(root)
	require.NoError(t, reloaded.Load())

	current := reloaded.Current()
	require.NotNil(t, current)
	assert.Equal(t, "v1", current.ID)
	assert.Equal(t, []string{"en", "fr"}, current.Codes)
	assert.True(t, current.HasLanguage("en"))

	// Restored table data and packs are usable.
	table, ok := current.Table("fr", "nouns")
	require.True(t, ok)
	assert.Len(t, table.Rows, 1)
	_, err := os.Stat(current.PackPath("en"))
	require.NoError(t, err)
}

func TestStore_LoadWithoutPointerIsEmpty(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "catalog"))
	require.NoError(t, store.Load())
	assert.Nil(t, store.Current())
}

// MARK: Concurrency

func TestStore_ConcurrentReadsSeeWholeSnapshots(t *testing.T) {
	store := newTestStore(t)
	publishSample(t, store, t.TempDir(), "v1")

	const readers = 12
	const iterations = 60

	var wg sync.WaitGroup
	// Capacity covers every reader plus the publisher goroutine so a failing
	// goroutine can never block on sending before the channel is drained.
	errCh := make(chan error, readers+1)

	// Readers repeatedly assert they always observe a self-consistent snapshot.
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				// Pin the snapshot for the whole read, exactly as an HTTP request
				// does, so its packs cannot be reclaimed mid-iteration.
				snapshot, release := store.Acquire()
				if snapshot == nil {
					release()
					errCh <- errors.New("reader observed a nil snapshot after first publish")
					return
				}
				// Every listed language must have matching data, stats and a pack.
				for _, code := range snapshot.CodesList() {
					if !snapshot.HasLanguage(code) {
						release()
						errCh <- errors.New("listed language missing from snapshot map")
						return
					}
					if _, err := os.Stat(snapshot.PackPath(code)); err != nil {
						release()
						errCh <- err
						return
					}
					if snapshot.Statistics(code) == nil {
						release()
						errCh <- errors.New("listed language has no statistics")
						return
					}
				}
				// Pack listing must never contain a file absent from the directory.
				for _, file := range snapshot.PackFiles() {
					if _, err := os.Stat(filepath.Join(snapshot.Dir(), file)); err != nil {
						release()
						errCh <- err
						return
					}
				}
				release()
			}
		}()
	}

	// A concurrent publisher replaces the snapshot several times.
	publishDone := make(chan struct{})
	go func() {
		defer close(publishDone)
		for version := 2; version <= 6; version++ {
			staging := t.TempDir()
			writeSamplePacks(t, staging)
			id := "v" + string(rune('0'+version))
			if _, err := store.Publish(context.Background(), PublishRequest{
				ID:          id,
				PublishedAt: "2026-12-03T00:00:00Z",
				StagingDir:  staging,
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	<-publishDone
	close(errCh)

	for err := range errCh {
		require.NoError(t, err)
	}

	// The final snapshot is one complete, internally consistent publication.
	final := store.Current()
	assert.Equal(t, "v6", final.ID)
	assert.Equal(t, []string{"en", "fr"}, final.Codes)
}

func TestStore_ConcurrentPublishesAreSerialized(t *testing.T) {
	store := newTestStore(t)

	const publishers = 8
	var wg sync.WaitGroup
	errCh := make(chan error, publishers)

	for i := 0; i < publishers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			staging := t.TempDir()
			writeSamplePacks(t, staging)
			_, err := store.Publish(context.Background(), PublishRequest{
				ID:          "pub-" + string(rune('a'+n)),
				PublishedAt: time.Now().UTC().Format(time.RFC3339),
				StagingDir:  staging,
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	// Exactly one snapshot directory survives regardless of interleaving.
	entries, err := os.ReadDir(store.snapshotsDir())
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	assert.Len(t, store.Current().Codes, 2)
}

// MARK: Validation

func TestStore_InvalidRequest(t *testing.T) {
	store := newTestStore(t)

	t.Run("missing ID", func(t *testing.T) {
		_, err := store.Publish(context.Background(), PublishRequest{
			PublishedAt: "2026-12-03T00:00:00Z",
			StagingDir:  t.TempDir(),
		})
		assert.ErrorIs(t, err, ErrInvalidPublish)
	})

	t.Run("missing staging directory", func(t *testing.T) {
		_, err := store.Publish(context.Background(), PublishRequest{
			ID:          "v1",
			PublishedAt: "2026-12-03T00:00:00Z",
			StagingDir:  filepath.Join(t.TempDir(), "missing"),
		})
		assert.ErrorIs(t, err, ErrInvalidPublish)
	})

	t.Run("case variants of a code resolve to the same language", func(t *testing.T) {
		// On case-insensitive filesystems two differently-cased pack names cannot
		// coexist, so the case-insensitive mapping is verified directly. This is
		// the same normalization listPackFiles uses to reject duplicate codes.
		assert.Equal(t, "en", codeFromPackFile("ENLanguageData.sqlite"))
		assert.Equal(t, "en", codeFromPackFile("enLanguageData.sqlite"))
		assert.Equal(t, "fr", codeFromPackFile("FRLanguageData.sqlite"))
		assert.Empty(t, codeFromPackFile("TranslationData.sqlite"))
		assert.Empty(t, codeFromPackFile("EN.sqlite"))
	})
}

// MARK: Snapshot Query Helpers

func TestSnapshot_StatisticsRequiresNounsAndVerbs(t *testing.T) {
	store := newTestStore(t)
	staging := t.TempDir()

	// German has nouns but no verbs, so it must not produce statistics.
	writePack(t, staging, "DELanguageData.sqlite",
		"CREATE TABLE nouns (noun TEXT)",
		"INSERT INTO nouns VALUES ('Haus')",
	)
	// English has both required tables.
	writeSamplePacks(t, staging)

	snapshot, err := store.Publish(context.Background(), PublishRequest{
		ID:          "v1",
		PublishedAt: "2026-12-03T00:00:00Z",
		StagingDir:  staging,
	})
	require.NoError(t, err)

	assert.Nil(t, snapshot.Statistics("de"))
	assert.NotNil(t, snapshot.Statistics("en"))

	all := snapshot.AllStatistics()
	codes := make([]string, 0, len(all))
	for _, stats := range all {
		codes = append(codes, stats.Code)
	}
	sort.Strings(codes)
	assert.Equal(t, []string{"en", "fr"}, codes)
}

func TestSnapshot_LanguageInfosReturnCopies(t *testing.T) {
	store := newTestStore(t)
	snapshot := publishSample(t, store, t.TempDir(), "v1")

	infos := snapshot.LanguageInfos()
	infos[0].DataTypes[0] = "mutated"

	// Mutating the projection must not change the immutable snapshot.
	assert.NotEqual(t, "mutated", snapshot.Language(infos[0].Code).DataTypes[0])
}
