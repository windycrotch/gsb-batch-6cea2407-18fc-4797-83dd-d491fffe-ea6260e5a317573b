// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/validators"
	"github.com/scribe-org/scribe-server/internal/constants"
)

// contractsArchiveName is the file name of the zip archive of all contracts.
const contractsArchiveName = "scribe_data_contracts.zip"

// GetContracts returns the data contract for a language as JSON, or a zip archive of all contracts.
//
// @Summary Retrieve data contracts
// @Description Returns a language's contract as JSON, or a byte-stable zip of all contracts built from the publish snapshot.
// @Tags Contracts
// @Accept  json
// @Produce  json,application/zip
// @Param lang query string false "Language code (ISO 639-1)" example(es)
// @Success 200 {file} file "The language's contract as JSON, or a zip archive of all contracts"
// @Header 200 {string} Content-Disposition "inline; filename={lang}.json, or attachment; filename=scribe_data_contracts.zip for all languages"
// @Failure 400 {object} models.ErrorResponse "Invalid language code provided"
// @Failure 404 {object} models.ErrorResponse "Language not supported"
// @Failure 503 {object} models.ErrorResponse "Data contracts are not available"
// @Router /api/v1/contracts [get]
func GetContracts(c *gin.Context) {
	lang := c.Query("lang")

	if lang == "" {
		snap, ok := requireSnapshot(c)
		if !ok {
			return
		}

		HandleFileDownload(c, contractsArchiveName, "application/zip", snap.Archive())
		return
	}

	if !validators.IsValidLanguageCode(lang) {
		HandleError(c, http.StatusBadRequest, constants.InvalidLanguageCodeError)
		return
	}

	snap, ok := requireSnapshot(c)
	if !ok {
		return
	}

	if _, supported := snap.Language(lang); !supported {
		HandleError(c, http.StatusNotFound, "Language '"+lang+"' not supported")
		return
	}

	contract, found := snap.ContractFor(lang)
	if !found {
		handleContractsError(c, fmt.Errorf("no contract in snapshot for %s: %w", lang, fs.ErrNotExist))
		return
	}

	HandleFileInline(c, lang+".json", "application/json; charset=utf-8", contract.JSON())
}

// handleContractsError sends a 503 if the contracts are missing and a 500 for other errors.
func handleContractsError(c *gin.Context, err error) {
	log.Printf("Error loading contracts: %v", err)
	if errors.Is(err, fs.ErrNotExist) {
		HandleError(c, http.StatusServiceUnavailable, constants.ContractsNotAvailableError)
		return
	}

	HandleError(c, http.StatusInternalServerError, "Failed to load contracts")
}
