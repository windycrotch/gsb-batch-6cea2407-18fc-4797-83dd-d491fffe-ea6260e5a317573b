// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/scribe-org/scribe-server/internal/constants"
	"github.com/scribe-org/scribe-server/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	enContract = "nouns:\n  genders:\n    canonical: [gender]\n"
	deContract = "prepositions:\n  case: grammaticalCase\n"
)

// writeContractFiles creates a contracts directory with the given files and returns its path.
func writeContractFiles(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	return dir
}

// setupContractsTestRouter creates a Gin engine for the contracts endpoint.
func setupContractsTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.GET("/api/v1/contracts", GetContracts)
	return router
}

// publishContractsSnapshot builds and publishes a snapshot with the given languages and contracts.
func publishContractsSnapshot(t *testing.T, langs []string, contractsDir string) *snapshot.Manager {
	t.Helper()

	dataTypes := map[string][]string{}
	versions := map[string]map[string]string{}
	for _, lang := range langs {
		dataTypes[lang] = []string{"nouns"}
		versions[lang] = map[string]string{"nouns_last_modified": "2026-10-20"}
	}

	manager := buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    langs,
		dataTypes:    dataTypes,
		versions:     versions,
		contractsDir: contractsDir,
	})
	setSupportedLanguages(t, langs)
	return manager
}

// getContracts sends a request to the contracts endpoint.
func getContracts(router *gin.Engine, query string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/contracts"+query, nil))
	return rec
}

// MARK: Endpoint

func TestGetContracts(t *testing.T) {
	t.Run("200 with a single contract as JSON", func(t *testing.T) {
		dir := writeContractFiles(t, map[string]string{"en.yaml": enContract, "de.yaml": deContract})
		router := setupContractsTestRouter(t)
		publishContractsSnapshot(t, []string{"de", "en"}, dir)

		rec := getContracts(router, "?lang=en")

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
		assert.Equal(t, `inline; filename="en.json"`, rec.Header().Get("Content-Disposition"))

		// The response is only the contract, without a wrapper such as contracts: en: ...
		assert.JSONEq(t, `{"nouns": {"genders": {"canonical": ["gender"]}}}`, rec.Body.String())
	})

	t.Run("200 with a zip archive of all contracts", func(t *testing.T) {
		dir := writeContractFiles(t, map[string]string{"en.yaml": enContract, "de.yaml": deContract})
		router := setupContractsTestRouter(t)
		publishContractsSnapshot(t, []string{"de", "en"}, dir)

		rec := getContracts(router, "")

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/zip", rec.Header().Get("Content-Type"))
		assert.Equal(t, `attachment; filename="scribe_data_contracts.zip"`, rec.Header().Get("Content-Disposition"))

		reader, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
		require.NoError(t, err)

		names := []string{}
		for _, file := range reader.File {
			names = append(names, file.Name)

			// Each contract in the archive is identical to the single contract response.
			content, err := file.Open()
			require.NoError(t, err)
			data, err := io.ReadAll(content)
			require.NoError(t, err)

			lang := strings.TrimSuffix(filepath.Base(file.Name), ".json")
			assert.Equal(t, getContracts(router, "?lang="+lang).Body.Bytes(), data)
		}
		assert.Equal(t, []string{"scribe_data_contracts/de.json", "scribe_data_contracts/en.json"}, names)
	})

	t.Run("archive is byte-identical for repeated requests of the same snapshot", func(t *testing.T) {
		dir := writeContractFiles(t, map[string]string{"en.yaml": enContract, "de.yaml": deContract})
		router := setupContractsTestRouter(t)
		manager := publishContractsSnapshot(t, []string{"de", "en"}, dir)

		first := getContracts(router, "")
		second := getContracts(router, "")

		require.Equal(t, http.StatusOK, first.Code)
		require.Equal(t, http.StatusOK, second.Code)
		assert.Equal(t, first.Body.Bytes(), second.Body.Bytes())

		// Rebuilding an identical snapshot also produces an identical archive.
		later := buildTestSnapshot(t, snapshotSourcesConfig{
			languages:    []string{"de", "en"},
			dataTypes:    map[string][]string{"de": {"nouns"}, "en": {"nouns"}},
			versions:     map[string]map[string]string{"de": {"nouns_last_modified": "2026-10-20"}, "en": {"nouns_last_modified": "2026-10-20"}},
			contractsDir: dir,
		})
		snap, err := later.Current()
		require.NoError(t, err)
		previous, err := manager.Current()
		require.NoError(t, err)
		assert.Equal(t, previous.Archive(), snap.Archive())
	})

	t.Run("400 for an invalid language code", func(t *testing.T) {
		router := setupContractsTestRouter(t)
		publishContractsSnapshot(t, []string{"en"}, writeContractFiles(t, map[string]string{"en.yaml": enContract}))

		for _, lang := range []string{"EN", "eng", "e1"} {
			rec := getContracts(router, "?lang="+lang)
			assert.Equal(t, http.StatusBadRequest, rec.Code, lang)
		}
	})

	t.Run("404 for a language without data", func(t *testing.T) {
		router := setupContractsTestRouter(t)
		publishContractsSnapshot(t, []string{"en"}, writeContractFiles(t, map[string]string{"en.yaml": enContract, "fr.yaml": enContract}))
		setSupportedLanguages(t, []string{"en", "fr"})

		rec := getContracts(router, "?lang=fr")

		require.Equal(t, http.StatusNotFound, rec.Code)
		assert.Contains(t, rec.Body.String(), "Language 'fr' not supported")
	})

	t.Run("503 when no publish snapshot is available", func(t *testing.T) {
		router := setupContractsTestRouter(t)
		useEmptyManager(t)
		setSupportedLanguages(t, []string{"en"})

		for _, query := range []string{"", "?lang=en"} {
			rec := getContracts(router, query)
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, query)
			var response models.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			assert.Equal(t, constants.SnapshotNotAvailableError, response.Error, query)
		}
	})

	t.Run("503 when the snapshot language has no contract collected", func(t *testing.T) {
		// The snapshot only contains the en contract, while the database lists both languages.
		dir := writeContractFiles(t, map[string]string{"en.yaml": enContract})
		router := setupContractsTestRouter(t)
		publishContractsSnapshot(t, []string{"de", "en"}, dir)

		rec := getContracts(router, "?lang=de")

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var response models.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		assert.Equal(t, constants.ContractsNotAvailableError, response.Error)
	})
}

// TestGetContractsIgnoresDirectoryChanges ensures the endpoint serves snapshot
// contents even when the contracts directory changes after the snapshot is built.
func TestGetContractsIgnoresDirectoryChanges(t *testing.T) {
	dir := writeContractFiles(t, map[string]string{"en.yaml": enContract})
	router := setupContractsTestRouter(t)
	publishContractsSnapshot(t, []string{"en"}, dir)

	before := getContracts(router, "")
	require.Equal(t, http.StatusOK, before.Code)

	// Modify and remove files after the snapshot was published; responses must not change.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "en.yaml"), []byte(deContract), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fr.yaml"), []byte(enContract), 0o600))

	after := getContracts(router, "")
	require.Equal(t, http.StatusOK, after.Code)
	assert.Equal(t, before.Body.Bytes(), after.Body.Bytes())
	assert.Equal(t, `inline; filename="en.json"`, getContracts(router, "?lang=en").Header().Get("Content-Disposition"))
}
