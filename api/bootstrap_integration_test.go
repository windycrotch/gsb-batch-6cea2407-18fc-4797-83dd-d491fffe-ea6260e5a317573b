// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/handlers"
	"github.com/scribe-org/scribe-server/models"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	_ "github.com/glebarez/sqlite"
)

// decodeBody unmarshals a recorder body into target.
func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, target any) error {
	t.Helper()
	return json.Unmarshal(rec.Body.Bytes(), target)
}

// TestInitCatalog_BootstrapsLegacyPacks verifies that a pre-catalog deployment
// keeps serving its existing packs after startup via a one-time import.
func TestInitCatalog_BootstrapsLegacyPacks(t *testing.T) {
	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previousMode) })

	root := t.TempDir()
	packs := filepath.Join(root, "packs")
	sqliteDir := filepath.Join(packs, "sqlite")
	require.NoError(t, os.MkdirAll(sqliteDir, 0o700))

	// A legacy pack exists before any catalog has been created.
	writeSQLitePack(t, sqliteDir, "ENLanguageData.sqlite", 2, 1)

	previousFS := viper.GetString("fileSystem")
	viper.Set("fileSystem", packs)
	t.Cleanup(func() {
		viper.Set("fileSystem", previousFS)
		catalogStore = nil
		handlers.ConfigureCatalog(nil)
	})

	require.NoError(t, initCatalog())
	require.NotNil(t, catalogStore)
	require.NotNil(t, catalogStore.Current())
	assert.True(t, catalogStore.Current().HasLanguage("en"))

	// The imported snapshot is immediately served by the API.
	router := gin.New()
	SetupRoutes(router)
	setupStaticFiles(router)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/languages", nil))
	require.Equal(t, http.StatusOK, rec.Code)

	var list models.AvailableLanguagesResponse
	require.NoError(t, decodeBody(t, rec, &list))
	require.Len(t, list.Languages, 1)
	assert.Equal(t, "en", list.Languages[0].Code)

	// Restarting loads the persisted snapshot without re-importing.
	require.NoError(t, initCatalog())
	assert.NotNil(t, catalogStore.Current())
}
