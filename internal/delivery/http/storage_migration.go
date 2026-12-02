package web

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	storageusecase "air_orchestrator/internal/usecase/storage"
)

// migrationDTO is the stable HTTP representation of a migration job. The
// service record carries the full lifecycle state; the DTO uses snake_case
// and never leaks internal worker tokens.
type migrationDTO struct {
	ID              uint64    `json:"id"`
	UserID          uint64    `json:"user_id"`
	State           string    `json:"state"`
	Phase           string    `json:"phase,omitempty"`
	SourceType      string    `json:"source_type,omitempty"`
	TargetType      string    `json:"target_type,omitempty"`
	Copied          int       `json:"copied"`
	Verified        int       `json:"verified"`
	Total           int       `json:"total"`
	Deleted         int       `json:"deleted"`
	CancelRequested bool      `json:"cancel_requested"`
	LastError       string    `json:"last_error,omitempty"`
	VerifiedKeys    []string  `json:"verified_keys,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

func toMigrationDTO(r storageusecase.MigrationRecord) migrationDTO {
	keys := r.VerifiedKeys
	if keys == nil {
		keys = []string{}
	}
	return migrationDTO{
		ID:              r.ID,
		UserID:          r.UserID,
		State:           string(r.State),
		Phase:           r.Phase,
		SourceType:      string(r.SourceType),
		TargetType:      string(r.TargetType),
		Copied:          r.Copied,
		Verified:        r.Verified,
		Total:           r.Total,
		Deleted:         r.Deleted,
		CancelRequested: r.CancelRequested,
		LastError:       r.LastError,
		VerifiedKeys:    keys,
		UpdatedAt:       r.UpdatedAt,
	}
}

func parseMigrationID(c *gin.Context) (uint64, bool) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid migration id"})
		return 0, false
	}
	return id, true
}

// StartStorageMigration godoc
// @Summary Запустить миграцию хранилища
// @Tags storage
// @Produce json
// @Security BearerAuth
// @Success 200 {object} map[string]any
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Failure 503 {object} map[string]string
// @Router /storage/migration [post]
//
// The job is created durably as "pending" and advanced by the migration
// worker / an immediate background kick; clients observe progress via GET.
// A second concurrent migration for the same user is rejected with 409.
func (w *Web) StartStorageMigration(c *gin.Context) {
	userID, ok := getUserID(c)
	if !ok {
		return
	}
	if w.storage == nil || w.storage.Migrations == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "migration is not configured"})
		return
	}

	record, err := w.storage.Migrations.StartForUser(c.Request.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, storageusecase.ErrMigrationActive):
			c.JSON(http.StatusConflict, gin.H{"error": "another storage migration is already active for this user"})
		case errors.Is(err, storageusecase.ErrMigrationConfig):
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to start migration: " + err.Error()})
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"id":          record.ID,
		"state":       string(record.State),
		"phase":       record.Phase,
		"source_type": string(record.SourceType),
		"target_type": string(record.TargetType),
	})
}

// GetStorageMigration godoc
// @Summary Получить статус миграции хранилища
// @Tags storage
// @Produce json
// @Security BearerAuth
// @Param id path integer true "ID миграции"
// @Success 200 {object} migrationDTO
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Router /storage/migration/{id} [get]
func (w *Web) GetStorageMigration(c *gin.Context) {
	userID, ok := getUserID(c)
	if !ok {
		return
	}
	id, ok := parseMigrationID(c)
	if !ok {
		return
	}
	if w.storage == nil || w.storage.Migrations == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "migration is not configured"})
		return
	}

	r, err := w.storage.Migrations.Get(c.Request.Context(), id)
	if err != nil || r.UserID != userID {
		c.JSON(http.StatusNotFound, gin.H{"error": "migration not found"})
		return
	}

	c.JSON(http.StatusOK, toMigrationDTO(r))
}

// CancelStorageMigration godoc
// @Summary Отменить миграцию хранилища
// @Tags storage
// @Security BearerAuth
// @Param id path integer true "ID миграции"
// @Success 204
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 409 {object} map[string]string
// @Router /storage/migration/{id}/cancel [post]
//
// Idempotent: cancelling a pending/running/failed job records the durable
// cancel intent and finalizes cleanup; cancelling an already cancelled or
// completed job returns 204 without any side effect. The job reaches
// "cancelled" only after objects written to the target are removed and the
// migration quota hold is released.
func (w *Web) CancelStorageMigration(c *gin.Context) {
	userID, ok := getUserID(c)
	if !ok {
		return
	}
	id, ok := parseMigrationID(c)
	if !ok {
		return
	}
	if w.storage == nil || w.storage.Migrations == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "migration is not configured"})
		return
	}

	r, err := w.storage.Migrations.Get(c.Request.Context(), id)
	if err != nil || r.UserID != userID {
		c.JSON(http.StatusNotFound, gin.H{"error": "migration not found"})
		return
	}

	if err := w.storage.Migrations.Cancel(c.Request.Context(), id); err != nil {
		if errors.Is(err, storageusecase.ErrMigrationNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "migration not found"})
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to cancel migration: " + err.Error()})
		return
	}

	c.Status(http.StatusNoContent)
}
