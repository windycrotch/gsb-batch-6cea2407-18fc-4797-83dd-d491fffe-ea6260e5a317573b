// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/internal/constants"
	"github.com/scribe-org/scribe-server/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorRouter runs handleContractsError inside a minimal engine.
func errorRouter(t *testing.T, err error) *httptest.ResponseRecorder {
	t.Helper()
	setGinTestMode(t)

	router := gin.New()
	router.GET("/err", func(c *gin.Context) { handleContractsError(c, err) })

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/err", nil))
	return rec
}

// TestHandleContractsError covers the 503 missing-contracts and 500 generic branches.
func TestHandleContractsError(t *testing.T) {
	t.Run("503 for an error wrapping fs.ErrNotExist", func(t *testing.T) {
		rec := errorRouter(t, fmt.Errorf("no contract: %w", fs.ErrNotExist))

		require.Equal(t, http.StatusServiceUnavailable, rec.Code)
		var response models.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		assert.Equal(t, constants.ContractsNotAvailableError, response.Error)
	})

	t.Run("500 for a generic error", func(t *testing.T) {
		rec := errorRouter(t, errors.New("unexpected failure"))

		require.Equal(t, http.StatusInternalServerError, rec.Code)
		var response models.ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
		assert.Equal(t, "Failed to load contracts", response.Error)
	})
}
