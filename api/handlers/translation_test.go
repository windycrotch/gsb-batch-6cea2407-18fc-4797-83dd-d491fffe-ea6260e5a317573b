// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/internal/constants"
	"github.com/scribe-org/scribe-server/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MARK: Translation Tests

type translationTableDataFunc func(targetLang, sourceLang string) (map[string]map[string]map[string]models.TranslationEntry, error)

func setupTranslationTestRouter(t *testing.T) *gin.Engine {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.GET("/api/v1/translations", GetTranslationData)
	return router
}

func setTranslationTableDataFunc(t *testing.T, fn translationTableDataFunc) {
	t.Helper()

	original := getTranslationTableData
	getTranslationTableData = fn
	t.Cleanup(func() {
		getTranslationTableData = original
	})
}

// TestGetTranslationData_SuccessResponseShape tests the successful retrieval of translations.
func TestGetTranslationData_SuccessResponseShape(t *testing.T) {
	router := setupTranslationTestRouter(t)

	mockData := map[string]map[string]map[string]models.TranslationEntry{
		"buch": {
			"noun": {
				"1": {Description: "ein gebundenes Schriftwerk", Translation: "book"},
				"2": {Description: "ein Notizheft", Translation: "notebook"},
			},
		},
		"laufen": {
			"verb": {
				"1": {Description: "sich schnell zu Fuß fortbewegen", Translation: "run"},
			},
		},
	}

	var capturedTarget, capturedSource string
	setTranslationTableDataFunc(t, func(targetLang, sourceLang string) (map[string]map[string]map[string]models.TranslationEntry, error) {
		capturedTarget = targetLang
		capturedSource = sourceLang
		return mockData, nil
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/translations?source_lang=de&target_lang=en", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp models.TranslationDataResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Equal(t, "en", capturedTarget)
	assert.Equal(t, "de", capturedSource)
	assert.Equal(t, "en", resp.TargetLang)
	assert.Equal(t, "de", resp.SourceLang)
	assert.Equal(t, mockData, resp.Data)
}

// TestGetTranslationData_EmptyTranslationCodeError covers missing source or target language parameters.
func TestGetTranslationData_EmptyTranslationCodeError(t *testing.T) {
	router := setupTranslationTestRouter(t)

	setTranslationTableDataFunc(t, func(string, string) (map[string]map[string]map[string]models.TranslationEntry, error) {
		t.Fatal("getTranslationTableData must not be called when language code is empty or missing")
		return nil, nil
	})

	for _, url := range []string{
		"/api/v1/translations",
		"/api/v1/translations?target_lang=en",
		"/api/v1/translations?source_lang=es",
		"/api/v1/translations?source_lang=&target_lang=en",
		"/api/v1/translations?source_lang=es&target_lang=",
		"/api/v1/translations?source_lang=&target_lang=",
	} {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code, url)
		var resp models.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, constants.EmptyTranslationCodeError, resp.Error)
	}
}

// TestGetTranslationData_InvalidTranslationLangCodeError covers invalid language code formats.
func TestGetTranslationData_InvalidTranslationLangCodeError(t *testing.T) {
	router := setupTranslationTestRouter(t)

	setTranslationTableDataFunc(t, func(string, string) (map[string]map[string]map[string]models.TranslationEntry, error) {
		t.Fatal("getTranslationTableData must not be called when language code format is invalid")
		return nil, nil
	})

	for _, url := range []string{
		"/api/v1/translations?source_lang=es&target_lang=EN",
		"/api/v1/translations?source_lang=es&target_lang=e",
		"/api/v1/translations?source_lang=es&target_lang=english",
		"/api/v1/translations?source_lang=es&target_lang=e1",
		"/api/v1/translations?source_lang=es&target_lang=en-us",
		"/api/v1/translations?source_lang=es&target_lang=e$",
		"/api/v1/translations?source_lang=ES&target_lang=en",
		"/api/v1/translations?source_lang=s&target_lang=en",
		"/api/v1/translations?source_lang=spanish&target_lang=en",
		"/api/v1/translations?source_lang=12&target_lang=en",
		"/api/v1/translations?source_lang=es_es&target_lang=en",
		"/api/v1/translations?source_lang=ES&target_lang=EN",
		"/api/v1/translations?source_lang=spanish&target_lang=english",
		"/api/v1/translations?source_lang=12&target_lang=34",
	} {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code, url)
		var resp models.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, constants.InvalidTranslationLangCodeError, resp.Error)
	}
}

// TestGetTranslationData_NotFound covers translation table does not exist errors.
func TestGetTranslationData_NotFound(t *testing.T) {
	router := setupTranslationTestRouter(t)

	tests := []struct {
		name       string
		sourceLang string
		targetLang string
		dbErr      error
		expected   string
	}{
		{
			name:       "table TranslationDataENFromES does not exist",
			sourceLang: "es",
			targetLang: "en",
			dbErr:      errors.New("translation table TranslationDataENFromES does not exist"),
			expected:   "No translation data for 'en' from 'es'",
		},
		{
			name:       "table TranslationDataDEFromBN does not exist",
			sourceLang: "bn",
			targetLang: "de",
			dbErr:      errors.New("translation table TranslationDataDEFromBN does not exist"),
			expected:   "No translation data for 'de' from 'bn'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setTranslationTableDataFunc(t, func(targetLang, sourceLang string) (map[string]map[string]map[string]models.TranslationEntry, error) {
				assert.Equal(t, tt.targetLang, targetLang)
				assert.Equal(t, tt.sourceLang, sourceLang)
				return nil, tt.dbErr
			})

			url := fmt.Sprintf("/api/v1/translations?source_lang=%s&target_lang=%s", tt.sourceLang, tt.targetLang)
			req := httptest.NewRequest(http.MethodGet, url, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			require.Equal(t, http.StatusNotFound, rec.Code)
			var resp models.ErrorResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, tt.expected, resp.Error)
		})
	}
}

// TestGetTranslationData_InternalServerError covers database query failures.
func TestGetTranslationData_InternalServerError(t *testing.T) {
	router := setupTranslationTestRouter(t)

	for _, dbErr := range []error{
		errors.New("dial tcp 127.0.0.1:3306: connect: connection refused"),
		errors.New("error querying TranslationDataENFromES: syntax error"),
		errors.New("error checking table existence: timeout"),
		errors.New("invalid translation table name"),
		errors.New("error scanning row: sql: expected 5 destination arguments in Scan, not 4"),
	} {
		setTranslationTableDataFunc(t, func(string, string) (map[string]map[string]map[string]models.TranslationEntry, error) {
			return nil, dbErr
		})

		req := httptest.NewRequest(http.MethodGet, "/api/v1/translations?source_lang=es&target_lang=en", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		var resp models.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, constants.ErrorFetchingTranslationData, resp.Error)
	}
}
