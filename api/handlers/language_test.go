// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/scribe-org/scribe-server/internal/constants"
	"github.com/scribe-org/scribe-server/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupLanguagesTestRouter creates a minimal Gin engine for the languages endpoint.
func setupLanguagesTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.GET("/api/v1/languages", GetAvailableLanguages)
	return router
}

// publishLanguagesSnapshot builds a snapshot from the given language information.
func publishLanguagesSnapshot(t *testing.T, dataTypes map[string][]string, versions map[string]map[string]string) *snapshot.Manager {
	t.Helper()

	langs := make([]string, 0, len(dataTypes))
	for lang := range dataTypes {
		langs = append(langs, lang)
	}

	manager := buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    langs,
		dataTypes:    dataTypes,
		versions:     versions,
		contractsDir: writeContractFiles(t, map[string]string{"en.yaml": enContract}),
	})
	setSupportedLanguages(t, langs)
	return manager
}

// TestGetAvailableLanguages tests the GET /api/v1/languages handler under snapshot scenarios.
func TestGetAvailableLanguages(t *testing.T) {
	t.Run("200 with the languages collected in the snapshot", func(t *testing.T) {
		router := setupLanguagesTestRouter(t)
		publishLanguagesSnapshot(t,
			map[string][]string{
				"en": {"nouns", "verbs"},
				"de": {"nouns", "verbs", "adjectives"},
			},
			map[string]map[string]string{
				"en": {"nouns_last_modified": "2026-10-20"},
				"de": {"nouns_last_modified": "2026-10-18"},
			},
		)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))

		var response models.AvailableLanguagesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))

		assert.Equal(t, models.AvailableLanguagesResponse{
			Languages: []models.LanguageInfo{
				{Code: "de", DataTypes: []string{"nouns", "verbs", "adjectives"}},
				{Code: "en", DataTypes: []string{"nouns", "verbs"}},
			},
		}, response)
	})

	t.Run("503 when no publish snapshot is available", func(t *testing.T) {
		router := setupLanguagesTestRouter(t)
		useEmptyManager(t)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var response models.ErrorResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		assert.Equal(t, constants.SnapshotNotAvailableError, response.Error)
	})

	t.Run("serves the old snapshot after a failed refresh", func(t *testing.T) {
		router := setupLanguagesTestRouter(t)
		manager := publishLanguagesSnapshot(t,
			map[string][]string{"en": {"nouns", "verbs"}},
			map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-20"}},
		)

		// Point the sources at a failing database and refresh; the old snapshot must remain.
		manager.SetSources(snapshot.Sources{
			GetAvailableLanguages: func() ([]string, error) { return nil, errors.New("database connection failed") },
			GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
			GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
			ContractsDir:          t.TempDir(),
		})
		result := manager.Refresh()
		require.Equal(t, snapshot.StatusFailed, result.Status)
		require.Error(t, result.Error)

		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		var response models.AvailableLanguagesResponse
		require.NoError(t, json.NewDecoder(rec.Body).Decode(&response))
		require.Len(t, response.Languages, 1)
		assert.Equal(t, "en", response.Languages[0].Code)
	})
}

// MARK: Language Version Tests

// setupLanguageVersionTestRouter creates a minimal Gin engine for testing GetLanguageVersion.
func setupLanguageVersionTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.GET("/api/v1/data-version/:lang", GetLanguageVersion)
	return router
}

// TestGetLanguageVersion_SuccessMapShape tests that GetLanguageVersion returns 200 with the snapshot's version map.
func TestGetLanguageVersion_SuccessMapShape(t *testing.T) {
	router := setupLanguageVersionTestRouter(t)
	expectedVersions := map[string]string{
		"nouns_last_modified":        "2026-10-20 14:32:00",
		"verbs_last_modified":        "2026-10-18 09:15:30",
		"prepositions_last_modified": "2026-09-01 00:00:00",
		"profanity_last_modified":    "2026-10-22 18:45:12",
	}
	publishLanguagesSnapshot(t,
		map[string][]string{"en": {"nouns", "verbs", "prepositions", "profanity"}, "fr": {"nouns"}},
		map[string]map[string]string{"en": expectedVersions, "fr": {"nouns_last_modified": "2026-09-01"}},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))

	var resp models.LanguageVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "en", resp.Language)
	assert.Equal(t, expectedVersions, resp.Versions)
}

// TestGetLanguageVersion_EmptyMap tests that a language with zero data types returns an empty map.
func TestGetLanguageVersion_EmptyMap(t *testing.T) {
	router := setupLanguageVersionTestRouter(t)
	publishLanguagesSnapshot(t,
		map[string][]string{"de": {}},
		map[string]map[string]string{"de": {}},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/data-version/de", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp models.LanguageVersionResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "de", resp.Language)
	assert.NotNil(t, resp.Versions)
	assert.Empty(t, resp.Versions)
}

// TestGetLanguageVersion_InvalidLanguageCode tests 400 responses for malformed language codes.
func TestGetLanguageVersion_InvalidLanguageCode(t *testing.T) {
	router := setupLanguageVersionTestRouter(t)
	publishLanguagesSnapshot(t,
		map[string][]string{"en": {"nouns"}, "de": {"nouns"}},
		map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-20"}, "de": {"nouns_last_modified": "2026-10-20"}},
	)

	tests := []struct {
		name string
		url  string
	}{
		{name: "uppercase ISO code", url: "/api/v1/data-version/EN"},
		{name: "mixed case ISO code", url: "/api/v1/data-version/En"},
		{name: "single letter code", url: "/api/v1/data-version/e"},
		{name: "three letter ISO code", url: "/api/v1/data-version/eng"},
		{name: "full language name", url: "/api/v1/data-version/english"},
		{name: "numeric code", url: "/api/v1/data-version/12"},
		{name: "code with digit", url: "/api/v1/data-version/e1"},
		{name: "code with hyphen", url: "/api/v1/data-version/en-us"},
		{name: "code with special character", url: "/api/v1/data-version/e$"},
		{name: "valid-length code not in supported languages", url: "/api/v1/data-version/xx"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.url, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			var resp models.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, constants.InvalidLanguageCodeError, resp.Error)
		})
	}
}

// TestGetLanguageVersion_NotFound tests 404 responses when a valid code is absent from the snapshot.
func TestGetLanguageVersion_NotFound(t *testing.T) {
	router := setupLanguageVersionTestRouter(t)
	publishLanguagesSnapshot(t,
		map[string][]string{"en": {"nouns"}, "fr": {"nouns"}},
		map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-20"}, "fr": {"nouns_last_modified": "2026-10-20"}},
	)
	// The validator accepts the code's format, but the snapshot doesn't contain the language.
	setSupportedLanguages(t, []string{"en", "fr", "es"})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/data-version/es", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusNotFound, rec.Code)
	var resp models.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "Language 'es' not supported", resp.Error)
}

// TestGetLanguageVersion_NoSnapshot tests 503 when no snapshot is published.
func TestGetLanguageVersion_NoSnapshot(t *testing.T) {
	router := setupLanguageVersionTestRouter(t)
	useEmptyManager(t)
	setSupportedLanguages(t, []string{"en"})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code)
	var resp models.ErrorResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, constants.SnapshotNotAvailableError, resp.Error)
}

// TestGetLanguageVersion_StableAcrossRequests tests repeated reads return the same snapshot data.
func TestGetLanguageVersion_StableAcrossRequests(t *testing.T) {
	router := setupLanguageVersionTestRouter(t)
	versions := map[string]string{"nouns_last_modified": "2026-10-20 14:32:00"}
	publishLanguagesSnapshot(t,
		map[string][]string{"en": {"nouns"}},
		map[string]map[string]string{"en": versions},
	)

	for range 3 {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/data-version/en", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		var resp models.LanguageVersionResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, versions, resp.Versions)
	}
}
