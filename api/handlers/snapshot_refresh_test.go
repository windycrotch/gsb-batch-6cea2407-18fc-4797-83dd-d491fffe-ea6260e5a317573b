// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/scribe-org/scribe-server/internal/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupRefreshRouter creates a Gin engine exposing the refresh endpoint.
func setupRefreshRouter(t *testing.T) *gin.Engine {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.POST("/api/v1/refresh", RefreshSnapshot)
	return router
}

func TestRefreshSnapshot_Success(t *testing.T) {
	router := setupRefreshRouter(t)
	buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    []string{"en"},
		dataTypes:    map[string][]string{"en": {"nouns"}},
		versions:     map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-20"}},
		contractsDir: writeContractFiles(t, map[string]string{"en.yaml": enContract}),
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/refresh", nil))

	require.Equal(t, http.StatusOK, rec.Code)
	var response RefreshSnapshotResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, string(snapshot.StatusRefreshed), response.Status)
	assert.NotZero(t, response.SnapshotID)
	assert.Empty(t, response.Error)
}

func TestRefreshSnapshot_FailureKeepsOldSnapshot(t *testing.T) {
	router := setupRefreshRouter(t)
	manager := buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    []string{"en"},
		dataTypes:    map[string][]string{"en": {"nouns"}},
		versions:     map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-20"}},
		contractsDir: writeContractFiles(t, map[string]string{"en.yaml": enContract}),
	})
	before, err := manager.Current()
	require.NoError(t, err)

	manager.SetSources(snapshot.Sources{
		GetAvailableLanguages: func() ([]string, error) { return nil, errors.New("database unavailable") },
		GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
		GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
		ContractsDir:          t.TempDir(),
	})

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/refresh", nil))

	require.Equal(t, http.StatusInternalServerError, rec.Code)
	var response RefreshSnapshotResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, string(snapshot.StatusFailed), response.Status)
	assert.Zero(t, response.SnapshotID)
	assert.Contains(t, response.Error, "database unavailable")

	after, err := manager.Current()
	require.NoError(t, err)
	assert.Equal(t, before.ID(), after.ID())
}

func TestRefreshSnapshot_InProgress(t *testing.T) {
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)

	manager := snapshot.NewManager(snapshot.Sources{
		GetAvailableLanguages: func() ([]string, error) {
			entered <- struct{}{}
			<-gate
			return []string{"en"}, nil
		},
		GetLanguageDataTypes: func(string) ([]string, error) { return []string{"nouns"}, nil },
		GetLanguageVersions:  func(string) (map[string]string, error) { return map[string]string{}, nil },
		ContractsDir:         writeContractFiles(t, map[string]string{"en.yaml": enContract}),
	})
	installTestManager(t, manager)
	router := setupRefreshRouter(t)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/refresh", nil))
		assert.Equal(t, http.StatusOK, rec.Code)
	}()

	<-entered

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/refresh", nil))

	require.Equal(t, http.StatusConflict, rec.Code)
	var response RefreshSnapshotResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
	assert.Equal(t, string(snapshot.StatusInProgress), response.Status)
	assert.Equal(t, constants.RefreshInProgressError, response.Error)

	close(gate)

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the blocking refresh did not finish")
	}
}
