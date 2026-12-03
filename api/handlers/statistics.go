// SPDX-License-Identifier: GPL-3.0-or-later

// Package handlers contains HTTP handlers for statistics-related API endpoints.
package handlers

import (
	"log"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/validators"
	"github.com/scribe-org/scribe-server/database"
	"github.com/scribe-org/scribe-server/internal/catalog"
	"github.com/scribe-org/scribe-server/models"
)

// Function variables to mock database queries in unit tests.
// Their defaults read from the active publication snapshot.
var (
	getAllLanguageStats = snapshotAllLanguageStats
	getLanguageStat     = snapshotLanguageStat
)

// snapshotAllLanguageStats returns statistics for every eligible language in
// the active snapshot, ordered by canonical language code.
func snapshotAllLanguageStats() ([]models.LanguageStatisticsReponse, error) {
	snapshot, release := acquireSnapshot()
	defer release()

	responses := []models.LanguageStatisticsReponse{}
	if snapshot == nil {
		return responses, nil
	}

	for _, stats := range snapshot.AllStatistics() {
		stats := stats
		responses = append(responses, statsResponse(&stats))
	}
	return responses, nil
}

// snapshotLanguageStat returns the raw statistics map of one published
// language, or nil when the language is unpublished or has no stats tables.
func snapshotLanguageStat(lang string) (map[string]any, error) {
	snapshot, release := acquireSnapshot()
	defer release()

	if snapshot == nil {
		return nil, nil
	}

	stats := snapshot.Statistics(lang)
	if stats == nil {
		return nil, nil
	}

	result := map[string]any{"code": stats.Code}
	if stats.Nouns != nil {
		result["nouns"] = *stats.Nouns
	}
	if stats.Verbs != nil {
		result["verbs"] = *stats.Verbs
	}
	if stats.Prepositions != nil {
		result["prepositions"] = *stats.Prepositions
	}
	if stats.Profanity != nil {
		result["profanity"] = *stats.Profanity
	}
	return result, nil
}

// statsResponse converts catalog statistics into the public response model,
// keeping the existing field names and nullability semantics.
func statsResponse(stats *catalog.Statistics) models.LanguageStatisticsReponse {
	raw := map[string]any{}
	if stats.Nouns != nil {
		raw["nouns"] = *stats.Nouns
	}
	if stats.Verbs != nil {
		raw["verbs"] = *stats.Verbs
	}
	if stats.Prepositions != nil {
		raw["prepositions"] = *stats.Prepositions
	}
	if stats.Profanity != nil {
		raw["profanity"] = *stats.Profanity
	}

	return database.BuildLanguageStatResponse(stats.Code, raw)
}

// GetLanguageStats handles GET /language-stats?codes=en,fr.
// @Summary Get statistics for one or multiple languages
// @Description Returns the number of nouns, verbs, prepositions and profanity entries for the given language codes (null if a language has none).
// @Tags Statistics
// @Accept json
// @Produce json
// @Param codes query string false "Comma-separated list of language codes to filter (e.g., fr,de,es)"
// @Success 200 {array} models.LanguageStatisticsReponse "List of language statistics"
// @Failure 400 {object} models.ErrorResponse "Bad request"
// @Failure 404 {object} models.ErrorResponse "Language not found"
// @Failure 500 {object} models.ErrorResponse "Internal server error"
// @Router /api/v1/language-stats [get]
func GetLanguageStats(c *gin.Context) {
	codesParam := c.Query("codes")

	if codesParam == "" {
		allStats, err := getAllLanguageStats()
		if err != nil {
			log.Printf("Error fetching all stats: %v", err)
			HandleError(c, http.StatusInternalServerError, "Failed to fetch all language statistics")
			return
		}
		HandleSuccess(c, allStats)
		return
	}

	requestedCodes := strings.Split(codesParam, ",")
	for i := range requestedCodes {
		requestedCodes[i] = strings.TrimSpace(requestedCodes[i])
	}

	// Snapshot path: membership and the reported code casing both come from the
	// same publication as the list, data and pack endpoints.
	snapshot, release := acquireSnapshot()
	defer release()
	if snapshot != nil {
		statsList := make([]models.LanguageStatisticsReponse, 0)
		for _, code := range requestedCodes {
			if code == "" || !validators.IsWellFormedLanguageCode(code) {
				continue
			}

			stats := snapshot.Statistics(code)
			if stats == nil {
				continue
			}
			statsList = append(statsList, statsResponse(stats))
		}

		if len(statsList) == 0 {
			HandleError(c, http.StatusNotFound, "No statistics found for requested languages")
			return
		}
		HandleSuccess(c, statsList)
		return
	}

	availableLanguages, err := getAvailableLanguages()
	if err != nil {
		log.Printf("Error checking available languages: %v", err)
		HandleError(c, http.StatusInternalServerError, "Failed to check available languages")
		return
	}

	supported := make([]string, 0)
	for _, code := range requestedCodes {
		if validators.IsLanguageSupported(code, availableLanguages) {
			supported = append(supported, code)
		}
	}

	statsList := make([]models.LanguageStatisticsReponse, 0)
	for _, code := range supported {
		stat, err := getLanguageStat(code)
		if err != nil {
			log.Printf("Error fetching stats for %s: %v", code, err)
			continue
		}
		if stat == nil {
			continue
		}

		statsList = append(statsList, database.BuildLanguageStatResponse(code, stat))
	}

	if len(statsList) == 0 {
		HandleError(c, http.StatusNotFound, "No statistics found for requested languages")
		return
	}

	HandleSuccess(c, statsList)
}
