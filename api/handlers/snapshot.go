// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/scribe-org/scribe-server/api/validators"
	"github.com/scribe-org/scribe-server/internal/constants"
)

// SnapshotManager owns the immutable publish snapshot served by the download
// endpoints. Its sources are resolved on every refresh, so configuration that
// is loaded after package initialization (the contracts directory) is picked up
// correctly. It is replaced in unit tests with a manager backed by stub
// sources, and reset by ResetSnapshotManager.
var SnapshotManager = snapshot.NewManagerWithProvider(snapshot.DefaultSources)

// ResetSnapshotManager restores a fresh manager using the default production
// sources. Tests that replace SnapshotManager call this in their cleanup.
func ResetSnapshotManager() {
	SnapshotManager = snapshot.NewManagerWithProvider(snapshot.DefaultSources)
}

// RefreshSnapshotResponse is the body returned by the refresh endpoint.
type RefreshSnapshotResponse struct {
	// Status is "refreshed", "in_progress" or "failed".
	Status string `json:"status"`
	// SnapshotID is the sequence number of the published snapshot. It is zero
	// when no new snapshot was published by this request.
	SnapshotID uint64 `json:"snapshot_id"`
	// Error describes the collection failure when status is "failed".
	Error string `json:"error,omitempty"`
}

// RefreshSnapshot rebuilds the publish snapshot from the current data sources.
//
// @Summary Rebuild the publish snapshot
// @Description Rebuilds the immutable publish snapshot. Only one refresh runs at a time and failed refreshes keep the previous snapshot.
// @Tags Snapshot
// @Accept  json
// @Produce  json
// @Success 200 {object} RefreshSnapshotResponse "A new snapshot was published"
// @Success 409 {object} RefreshSnapshotResponse "A refresh is already in progress"
// @Failure 500 {object} RefreshSnapshotResponse "The refresh failed and the previous snapshot remains active"
// @Router /api/v1/refresh [post]
func RefreshSnapshot(c *gin.Context) {
	result := SnapshotManager.Refresh()

	switch result.Status {
	case snapshot.StatusInProgress:
		c.JSON(http.StatusConflict, RefreshSnapshotResponse{
			Status: string(snapshot.StatusInProgress),
			Error:  constants.RefreshInProgressError,
		})
		return

	case snapshot.StatusFailed:
		message := constants.RefreshFailedError
		if result.Error != nil {
			message = result.Error.Error()
		}
		c.JSON(http.StatusInternalServerError, RefreshSnapshotResponse{
			Status: string(snapshot.StatusFailed),
			Error:  message,
		})
		return
	}

	// A successful refresh also updates the language validator so language
	// code validation matches the freshly published snapshot.
	validators.InitLanguageValidator(languageCodes(result.Snapshot))

	c.JSON(http.StatusOK, RefreshSnapshotResponse{
		Status:     string(snapshot.StatusRefreshed),
		SnapshotID: result.Snapshot.ID(),
	})
}

// languageCodes returns the language codes collected in a snapshot.
func languageCodes(snap *snapshot.Snapshot) []string {
	if snap == nil {
		return nil
	}

	languages := snap.Languages()
	codes := make([]string, 0, len(languages))
	for _, language := range languages {
		codes = append(codes, language.Code())
	}

	return codes
}
