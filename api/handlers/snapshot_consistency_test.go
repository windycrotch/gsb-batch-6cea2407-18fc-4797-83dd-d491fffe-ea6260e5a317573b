// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/scribe-org/scribe-server/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupDownloadRouter wires all three download endpoints onto one engine so
// cross-endpoint snapshot consistency can be asserted through real requests.
func setupDownloadRouter(t *testing.T) *gin.Engine {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.GET("/api/v1/languages", GetAvailableLanguages)
	router.GET("/api/v1/data-version/:lang", GetLanguageVersion)
	router.GET("/api/v1/contracts", GetContracts)
	return router
}

// TestEndpointsShareOneSnapshot verifies that /languages, /data-version and
// /contracts all read from the same published snapshot and that a refresh
// moves all three to the new snapshot atomically.
func TestEndpointsShareOneSnapshot(t *testing.T) {
	router := setupDownloadRouter(t)
	dir := writeContractFiles(t, map[string]string{
		"en.yaml": enContract,
		"de.yaml": deContract,
	})

	firstVersions := map[string]map[string]string{
		"en": {"nouns_last_modified": "2026-10-01"},
		"de": {"nouns_last_modified": "2026-09-01"},
	}
	manager := buildTestSnapshot(t, snapshotSourcesConfig{
		languages: []string{"de", "en"},
		dataTypes: map[string][]string{
			"de": {"nouns"},
			"en": {"nouns", "verbs"},
		},
		versions:     firstVersions,
		contractsDir: dir,
	})
	setSupportedLanguages(t, []string{"de", "en"})

	// All three endpoints reflect the first snapshot.
	languagesRec := httptest.NewRecorder()
	router.ServeHTTP(languagesRec, httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil))
	require.Equal(t, http.StatusOK, languagesRec.Code)
	var languages models.AvailableLanguagesResponse
	require.NoError(t, json.Unmarshal(languagesRec.Body.Bytes(), &languages))
	require.Len(t, languages.Languages, 2)
	assert.Equal(t, "de", languages.Languages[0].Code)
	assert.Equal(t, "en", languages.Languages[1].Code)

	versionRec := httptest.NewRecorder()
	router.ServeHTTP(versionRec, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil))
	require.Equal(t, http.StatusOK, versionRec.Code)
	var version models.LanguageVersionResponse
	require.NoError(t, json.Unmarshal(versionRec.Body.Bytes(), &version))
	assert.Equal(t, firstVersions["en"], version.Versions)

	archiveRec := httptest.NewRecorder()
	router.ServeHTTP(archiveRec, httptest.NewRequest(http.MethodGet, "/api/v1/contracts", nil))
	require.Equal(t, http.StatusOK, archiveRec.Code)

	contractRec := httptest.NewRecorder()
	router.ServeHTTP(contractRec, httptest.NewRequest(http.MethodGet, "/api/v1/contracts?lang=en", nil))
	require.Equal(t, http.StatusOK, contractRec.Code)
	assert.JSONEq(t, `{"nouns": {"genders": {"canonical": ["gender"]}}}`, contractRec.Body.String())

	// Publish a second snapshot with changed versions and an added language.
	secondVersions := map[string]map[string]string{
		"de": {"nouns_last_modified": "2026-11-01"},
		"en": {"nouns_last_modified": "2026-11-02", "verbs_last_modified": "2026-11-03"},
		"fr": {"nouns_last_modified": "2026-11-04"},
	}
	manager.SetSources(snapshot.Sources{
		GetAvailableLanguages: func() ([]string, error) { return []string{"de", "en", "fr"}, nil },
		GetLanguageDataTypes: func(lang string) ([]string, error) {
			if lang == "en" {
				return []string{"nouns", "verbs"}, nil
			}
			return []string{"nouns"}, nil
		},
		GetLanguageVersions: func(lang string) (map[string]string, error) {
			return secondVersions[lang], nil
		},
		ContractsDir: dir,
	})
	result := manager.Refresh()
	require.Equal(t, snapshot.StatusRefreshed, result.Status)
	setSupportedLanguages(t, []string{"de", "en", "fr"})

	// Every endpoint now reflects the second snapshot together.
	languagesRec = httptest.NewRecorder()
	router.ServeHTTP(languagesRec, httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil))
	require.Equal(t, http.StatusOK, languagesRec.Code)
	require.NoError(t, json.Unmarshal(languagesRec.Body.Bytes(), &languages))
	assert.Len(t, languages.Languages, 3)

	versionRec = httptest.NewRecorder()
	router.ServeHTTP(versionRec, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil))
	require.Equal(t, http.StatusOK, versionRec.Code)
	require.NoError(t, json.Unmarshal(versionRec.Body.Bytes(), &version))
	assert.Equal(t, secondVersions["en"], version.Versions)

	// fr is only in the second snapshot, so it is now visible on every relevant endpoint.
	frVersionRec := httptest.NewRecorder()
	router.ServeHTTP(frVersionRec, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/fr", nil))
	assert.Equal(t, http.StatusOK, frVersionRec.Code)
}

// TestArchiveStableWithinSnapshot verifies byte-identical archives and stable
// entry ordering across repeated requests.
func TestArchiveStableWithinSnapshot(t *testing.T) {
	router := setupDownloadRouter(t)
	buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    []string{"de", "en"},
		dataTypes:    map[string][]string{"de": {"nouns"}, "en": {"nouns"}},
		versions:     map[string]map[string]string{"de": {"nouns_last_modified": "2026-10-01"}, "en": {"nouns_last_modified": "2026-10-02"}},
		contractsDir: writeContractFiles(t, map[string]string{"en.yaml": enContract, "de.yaml": deContract}),
	})
	setSupportedLanguages(t, []string{"de", "en"})

	fetchArchive := func() []byte {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/contracts", nil))
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.Bytes()
	}

	first := fetchArchive()
	for range 4 {
		assert.Equal(t, first, fetchArchive())
	}

	reader, err := zip.NewReader(bytes.NewReader(first), int64(len(first)))
	require.NoError(t, err)
	names := make([]string, 0, len(reader.File))
	for _, file := range reader.File {
		names = append(names, file.Name)
		content, err := file.Open()
		require.NoError(t, err)
		_, err = io.ReadAll(content)
		require.NoError(t, err)
	}
	assert.Equal(t, []string{"scribe_data_contracts/de.json", "scribe_data_contracts/en.json"}, names)
}

// TestSnapshotNotFoundAndBadRequest verifies 404 for unknown languages and 400
// for invalid language codes on the snapshot-backed endpoints.
func TestSnapshotNotFoundAndBadRequest(t *testing.T) {
	router := setupDownloadRouter(t)
	buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    []string{"en"},
		dataTypes:    map[string][]string{"en": {"nouns"}},
		versions:     map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-01"}},
		contractsDir: writeContractFiles(t, map[string]string{"en.yaml": enContract}),
	})
	setSupportedLanguages(t, []string{"en", "fr"})

	t.Run("404 when the language is absent from the snapshot", func(t *testing.T) {
		versionRec := httptest.NewRecorder()
		router.ServeHTTP(versionRec, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/fr", nil))
		assert.Equal(t, http.StatusNotFound, versionRec.Code)

		contractRec := httptest.NewRecorder()
		router.ServeHTTP(contractRec, httptest.NewRequest(http.MethodGet, "/api/v1/contracts?lang=fr", nil))
		assert.Equal(t, http.StatusNotFound, contractRec.Code)
	})

	t.Run("400 for invalid language codes", func(t *testing.T) {
		for _, lang := range []string{"EN", "e", "eng", "12", "e!"} {
			versionRec := httptest.NewRecorder()
			router.ServeHTTP(versionRec, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/"+lang, nil))
			assert.Equal(t, http.StatusBadRequest, versionRec.Code, lang)

			contractRec := httptest.NewRecorder()
			router.ServeHTTP(contractRec, httptest.NewRequest(http.MethodGet, "/api/v1/contracts?lang="+lang, nil))
			assert.Equal(t, http.StatusBadRequest, contractRec.Code, lang)
		}
	})
}

// TestFailedRefreshDoesNotChangeResponses verifies a failed refresh leaves all
// three endpoints serving the previous snapshot unchanged.
func TestFailedRefreshDoesNotChangeResponses(t *testing.T) {
	router := setupDownloadRouter(t)
	dir := writeContractFiles(t, map[string]string{"en.yaml": enContract})
	manager := buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    []string{"en"},
		dataTypes:    map[string][]string{"en": {"nouns"}},
		versions:     map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-01"}},
		contractsDir: dir,
	})
	setSupportedLanguages(t, []string{"en"})

	beforeLanguages := httptest.NewRecorder()
	router.ServeHTTP(beforeLanguages, httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil))
	beforeVersion := httptest.NewRecorder()
	router.ServeHTTP(beforeVersion, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil))
	beforeArchive := httptest.NewRecorder()
	router.ServeHTTP(beforeArchive, httptest.NewRequest(http.MethodGet, "/api/v1/contracts", nil))

	manager.SetSources(snapshot.Sources{
		GetAvailableLanguages: func() ([]string, error) { return nil, errors.New("database unavailable") },
		GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
		GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
		ContractsDir:          t.TempDir(),
	})
	require.Equal(t, snapshot.StatusFailed, manager.Refresh().Status)

	afterLanguages := httptest.NewRecorder()
	router.ServeHTTP(afterLanguages, httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil))
	afterVersion := httptest.NewRecorder()
	router.ServeHTTP(afterVersion, httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil))
	afterArchive := httptest.NewRecorder()
	router.ServeHTTP(afterArchive, httptest.NewRequest(http.MethodGet, "/api/v1/contracts", nil))

	assert.Equal(t, beforeLanguages.Body.Bytes(), afterLanguages.Body.Bytes())
	assert.Equal(t, beforeVersion.Body.Bytes(), afterVersion.Body.Bytes())
	assert.Equal(t, beforeArchive.Body.Bytes(), afterArchive.Body.Bytes())
}
