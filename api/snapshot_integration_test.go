// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/handlers"
	"github.com/scribe-org/scribe-server/internal/catalog"
	"github.com/scribe-org/scribe-server/models"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/glebarez/sqlite"
)

// writeSQLitePack creates a language pack with nouns and verbs tables.
func writeSQLitePack(t *testing.T, dir, fileName string, nouns, verbs int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))

	path := filepath.Join(dir, fileName)
	// Remove any pre-existing file so repeated releases stay idempotent.
	require.NoError(t, os.RemoveAll(path))

	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	_, err = db.Exec("CREATE TABLE nouns (noun TEXT, lastModified TEXT)")
	require.NoError(t, err)
	for i := 0; i < nouns; i++ {
		_, err = db.Exec("INSERT INTO nouns VALUES (?, '2026-10-20')", "noun")
		require.NoError(t, err)
	}

	_, err = db.Exec("CREATE TABLE verbs (verb TEXT, lastModified TEXT)")
	require.NoError(t, err)
	for i := 0; i < verbs; i++ {
		_, err = db.Exec("INSERT INTO verbs VALUES (?, '2026-10-18')", "verb")
		require.NoError(t, err)
	}
}

// snapshotTestEnv bundles a configured router, catalog store and directories.
type snapshotTestEnv struct {
	t       *testing.T
	router  *gin.Engine
	store   *catalog.Store
	packs   string
	staging string
}

func newSnapshotTestEnv(t *testing.T) *snapshotTestEnv {
	t.Helper()

	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previousMode) })

	root := t.TempDir()
	packs := filepath.Join(root, "packs")
	require.NoError(t, os.MkdirAll(filepath.Join(packs, "sqlite"), 0o700))

	previousFS := viper.GetString("fileSystem")
	viper.Set("fileSystem", packs)
	t.Cleanup(func() { viper.Set("fileSystem", previousFS) })

	store := catalog.NewStore(filepath.Join(root, "catalog"))
	ConfigureCatalogStore(store)
	t.Cleanup(func() {
		catalogStore = nil
		handlers.ConfigureCatalog(nil)
	})

	router := gin.New()
	SetupRoutes(router)
	setupStaticFiles(router)

	return &snapshotTestEnv{
		t:       t,
		router:  router,
		store:   store,
		packs:   packs,
		staging: filepath.Join(root, "staging"),
	}
}

func (e *snapshotTestEnv) get(path string) *httptest.ResponseRecorder {
	e.t.Helper()
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// publish builds a fresh release directory with the requested packs and publishes it.
func (e *snapshotTestEnv) publish(id string, packs map[string]struct{ nouns, verbs int }) *catalog.Snapshot {
	e.t.Helper()

	release := filepath.Join(e.staging, id)
	require.NoError(e.t, os.MkdirAll(release, 0o700))
	for file, counts := range packs {
		writeSQLitePack(e.t, release, file, counts.nouns, counts.verbs)
	}

	snapshot, err := e.store.Publish(context.Background(), catalog.PublishRequest{
		ID:          id,
		PublishedAt: "2026-12-03T00:00:00Z",
		StagingDir:  release,
	})
	require.NoError(e.t, err)
	return snapshot
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &value))
	return value
}

// MARK: Full Snapshot Consistency

func TestSnapshot_PublishMakesAllEndpointsConsistent(t *testing.T) {
	env := newSnapshotTestEnv(t)
	env.publish("v1", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 3, verbs: 2},
		"FRLanguageData.sqlite": {nouns: 1, verbs: 1},
	})

	t.Run("language list reflects the snapshot", func(t *testing.T) {
		rec := env.get("/api/v1/languages")
		require.Equal(t, http.StatusOK, rec.Code)

		resp := decode[models.AvailableLanguagesResponse](t, rec)
		codes := make([]string, 0, len(resp.Languages))
		for _, info := range resp.Languages {
			codes = append(codes, info.Code)
			assert.Equal(t, []string{"nouns", "verbs"}, info.DataTypes)
		}
		sort.Strings(codes)
		assert.Equal(t, []string{"en", "fr"}, codes)
	})

	t.Run("data endpoint serves published languages and 404s the rest", func(t *testing.T) {
		rec := env.get("/api/v1/data/en")
		require.Equal(t, http.StatusOK, rec.Code)
		data := decode[models.LanguageDataResponse](t, rec)
		assert.Equal(t, "en", data.Language)
		assert.Contains(t, data.Data, "nouns")
		assert.Len(t, data.Data["nouns"], 3)

		// Case-insensitive mapping is verified through the catalog projection,
		// since the HTTP API contract requires lowercase ISO 639-1 codes.
		assert.True(t, env.store.Current().HasLanguage("EN"))
		assert.Equal(t, "en", env.store.Current().Language("EN").Code)

		// A malformed (uppercase) code is a 400; an unpublished lowercase code
		// is a clean 404, not a 500 or empty object.
		require.Equal(t, http.StatusBadRequest, env.get("/api/v1/data/EN").Code)
		missing := env.get("/api/v1/data/de")
		require.Equal(t, http.StatusNotFound, missing.Code)
	})

	t.Run("version endpoint shares the snapshot language set", func(t *testing.T) {
		rec := env.get("/api/v1/data-version/fr")
		require.Equal(t, http.StatusOK, rec.Code)
		version := decode[models.LanguageVersionResponse](t, rec)
		assert.Equal(t, "fr", version.Language)
		assert.Equal(t, "2026-10-20", version.Versions["nouns_last_modified"])

		require.Equal(t, http.StatusNotFound, env.get("/api/v1/data-version/de").Code)
	})

	t.Run("statistics use canonical codes and match the list", func(t *testing.T) {
		rec := env.get("/api/v1/language-stats")
		require.Equal(t, http.StatusOK, rec.Code)
		stats := decode[[]models.LanguageStatisticsReponse](t, rec)

		codes := make([]string, 0, len(stats))
		for _, entry := range stats {
			codes = append(codes, entry.Code)
			require.NotNil(t, entry.Nouns)
			require.NotNil(t, entry.Verbs)
		}
		sort.Strings(codes)
		assert.Equal(t, []string{"en", "fr"}, codes)

		// Filtering reports the canonical lowercase codes from the snapshot.
		filtered := env.get("/api/v1/language-stats?codes=en,fr")
		require.Equal(t, http.StatusOK, filtered.Code)
		filteredStats := decode[[]models.LanguageStatisticsReponse](t, filtered)
		assert.Len(t, filteredStats, 2)
		for _, entry := range filteredStats {
			assert.Equal(t, strings.ToLower(entry.Code), entry.Code)
		}

		// Case-insensitive membership is guaranteed by the catalog projection.
		assert.NotNil(t, env.store.Current().Statistics("EN"))

		// An unpublished code yields 404 rather than a 500 or empty object.
		require.Equal(t, http.StatusNotFound, env.get("/api/v1/language-stats?codes=de").Code)
	})

	t.Run("pack list and downloads reflect the same snapshot", func(t *testing.T) {
		rec := env.get("/packs/sqlite/list")
		require.Equal(t, http.StatusOK, rec.Code)
		files := decode[[]string](t, rec)
		sort.Strings(files)
		assert.Equal(t, []string{"ENLanguageData.sqlite", "FRLanguageData.sqlite"}, files)

		download := env.get("/packs/sqlite/ENLanguageData.sqlite")
		require.Equal(t, http.StatusOK, download.Code)
		assert.Equal(t, `attachment; filename="ENLanguageData.sqlite"`, download.Header().Get("Content-Disposition"))
		assert.Equal(t, "application/x-sqlite3", download.Header().Get("Content-Type"))
		assert.Equal(t, "binary", download.Header().Get("Content-Transfer-Encoding"))
		assert.Equal(t, "File Transfer", download.Header().Get("Content-Description"))

		// A pack absent from the snapshot is not downloadable even if a stale
		// file with that name exists in the legacy packs directory.
		require.NoError(t, os.WriteFile(
			filepath.Join(env.packs, "sqlite", "DELanguageData.sqlite"), []byte("stale"), 0o600))
		require.Equal(t, http.StatusNotFound, env.get("/packs/sqlite/DELanguageData.sqlite").Code)

		staleList := env.get("/packs/sqlite/list")
		staleFiles := decode[[]string](t, staleList)
		assert.NotContains(t, staleFiles, "DELanguageData.sqlite")
	})
}

// MARK: Replacement Is Atomic and Cleans Up

func TestSnapshot_NewVersionReplacesAtomically(t *testing.T) {
	env := newSnapshotTestEnv(t)
	env.publish("v1", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 3, verbs: 2},
		"FRLanguageData.sqlite": {nouns: 1, verbs: 1},
	})

	// v2 drops French and changes English content.
	env.publish("v2", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 5, verbs: 4},
	})

	// French is gone from every view of the new snapshot.
	require.Equal(t, http.StatusNotFound, env.get("/api/v1/data/fr").Code)
	require.Equal(t, http.StatusNotFound, env.get("/api/v1/data-version/fr").Code)
	require.Equal(t, http.StatusNotFound, env.get("/api/v1/language-stats?codes=fr").Code)

	list := decode[models.AvailableLanguagesResponse](t, env.get("/api/v1/languages"))
	assert.Len(t, list.Languages, 1)
	assert.Equal(t, "en", list.Languages[0].Code)

	packFiles := decode[[]string](t, env.get("/packs/sqlite/list"))
	assert.Equal(t, []string{"ENLanguageData.sqlite"}, packFiles)

	// English now reflects v2 content.
	data := decode[models.LanguageDataResponse](t, env.get("/api/v1/data/en"))
	assert.Len(t, data.Data["nouns"], 5)

	// The old French pack file was cleaned from the snapshot storage.
	_, err := os.Stat(filepath.Join(env.store.Current().Dir(), "FRLanguageData.sqlite"))
	assert.True(t, os.IsNotExist(err))
}

// MARK: Failed Publish Keeps the Previous Snapshot

func TestSnapshot_FailedPublishKeepsPreviousSnapshot(t *testing.T) {
	env := newSnapshotTestEnv(t)
	env.publish("v1", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 3, verbs: 2},
	})

	// Build a release and corrupt the only pack before publishing.
	release := filepath.Join(env.staging, "broken")
	require.NoError(t, os.MkdirAll(release, 0o700))
	writeSQLitePack(t, release, "FRLanguageData.sqlite", 1, 1)
	require.NoError(t, os.WriteFile(filepath.Join(release, "FRLanguageData.sqlite"),
		[]byte("corrupt"), 0o600))

	_, err := env.store.Publish(context.Background(), catalog.PublishRequest{
		ID: "v2-broken", PublishedAt: "2026-12-03T00:00:00Z", StagingDir: release,
	})
	require.Error(t, err)

	// v1 stays fully available across every endpoint.
	assert.Equal(t, "v1", env.store.Current().ID)
	require.Equal(t, http.StatusOK, env.get("/api/v1/data/en").Code)
	require.Equal(t, http.StatusNotFound, env.get("/api/v1/data/fr").Code)
	assert.Equal(t, []string{"ENLanguageData.sqlite"}, decode[[]string](t, env.get("/packs/sqlite/list")))
}

// MARK: Repeated Publish

func TestSnapshot_RepeatedPublishDoesNotDuplicate(t *testing.T) {
	env := newSnapshotTestEnv(t)
	first := env.publish("v1", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 2, verbs: 1},
	})
	second := env.publish("v1", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 2, verbs: 1},
	})

	assert.Same(t, first, second)
	entries, err := os.ReadDir(filepath.Join(env.store.Current().Dir(), ".."))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// MARK: Concurrent Publish and Read

func TestSnapshot_ConcurrentPublishAndRead(t *testing.T) {
	env := newSnapshotTestEnv(t)
	env.publish("v1", map[string]struct{ nouns, verbs int }{
		"ENLanguageData.sqlite": {nouns: 1, verbs: 1},
	})

	const readers = 10
	var wg sync.WaitGroup
	errCh := make(chan error, readers+1)
	publishDone := make(chan struct{})

	// Readers assert every observed response is internally consistent: every
	// listed language has data, versions and a pack in the same set.
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				listRec := env.get("/api/v1/languages")
				if listRec.Code != http.StatusOK {
					errCh <- assert.AnError
					return
				}
				var list models.AvailableLanguagesResponse
				if err := json.Unmarshal(listRec.Body.Bytes(), &list); err != nil {
					errCh <- err
					return
				}

				packRec := env.get("/packs/sqlite/list")
				if packRec.Code != http.StatusOK {
					errCh <- assert.AnError
					return
				}
				var packs []string
				if err := json.Unmarshal(packRec.Body.Bytes(), &packs); err != nil {
					errCh <- err
					return
				}

				if len(list.Languages) != len(packs) {
					errCh <- assert.AnError
					return
				}

				for _, info := range list.Languages {
					if env.get("/api/v1/data/"+info.Code).Code != http.StatusOK {
						errCh <- assert.AnError
						return
					}
					if env.get("/api/v1/data-version/"+info.Code).Code != http.StatusOK {
						errCh <- assert.AnError
						return
					}
				}
			}
		}()
	}

	go func() {
		defer close(publishDone)
		for version := 2; version <= 5; version++ {
			release := filepath.Join(env.staging, "v"+string(rune('0'+version)))
			if err := os.MkdirAll(release, 0o700); err != nil {
				errCh <- err
				return
			}
			writeSQLitePack(env.t, release, "ENLanguageData.sqlite", version, 1)
			if _, err := env.store.Publish(context.Background(), catalog.PublishRequest{
				ID:          "v" + string(rune('0'+version)),
				PublishedAt: "2026-12-03T00:00:00Z",
				StagingDir:  release,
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

	assert.Equal(t, "v5", env.store.Current().ID)
}
