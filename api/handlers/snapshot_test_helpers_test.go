// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/scribe-org/scribe-server/api/validators"
	"github.com/stretchr/testify/require"
)

// snapshotSourcesConfig describes the stub data sources used to build a test snapshot.
type snapshotSourcesConfig struct {
	languages    []string
	languagesErr error
	dataTypes    map[string][]string
	dataTypesErr error
	versions     map[string]map[string]string
	versionsErr  error
	contractsDir string
	now          time.Time
}

// buildTestSnapshot builds and publishes a snapshot into a fresh manager from stub sources.
func buildTestSnapshot(t *testing.T, config snapshotSourcesConfig) *snapshot.Manager {
	t.Helper()

	sources := snapshot.Sources{
		GetAvailableLanguages: func() ([]string, error) {
			return config.languages, config.languagesErr
		},
		GetLanguageDataTypes: func(lang string) ([]string, error) {
			if config.dataTypesErr != nil {
				return nil, config.dataTypesErr
			}
			return config.dataTypes[lang], nil
		},
		GetLanguageVersions: func(lang string) (map[string]string, error) {
			if config.versionsErr != nil {
				return nil, config.versionsErr
			}
			return config.versions[lang], nil
		},
		ContractsDir: config.contractsDir,
	}
	if !config.now.IsZero() {
		sources.Now = func() time.Time { return config.now }
	}

	manager := snapshot.NewManager(sources)
	result := manager.Refresh()
	require.Equal(t, snapshot.StatusRefreshed, result.Status, "expected the test snapshot build to succeed")
	require.NotNil(t, result.Snapshot)

	installTestManager(t, manager)
	return manager
}

// installTestManager replaces the package snapshot manager for a test and restores it afterwards.
func installTestManager(t *testing.T, manager *snapshot.Manager) {
	t.Helper()

	previous := SnapshotManager
	SnapshotManager = manager
	t.Cleanup(func() { SnapshotManager = previous })
}

// useEmptyManager installs a manager with no published snapshot.
func useEmptyManager(t *testing.T) *snapshot.Manager {
	t.Helper()

	manager := snapshot.NewManager(snapshot.Sources{
		GetAvailableLanguages: func() ([]string, error) { return nil, nil },
		GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
		GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
		ContractsDir:          t.TempDir(),
	})
	installTestManager(t, manager)
	return manager
}

// setGinTestMode switches Gin to test mode and restores the previous mode.
func setGinTestMode(t *testing.T) {
	t.Helper()

	previousMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(previousMode) })
}

// setSupportedLanguages initializes the language validator for a test.
func setSupportedLanguages(t *testing.T, langs []string) {
	t.Helper()

	validators.InitLanguageValidator(langs)
	t.Cleanup(func() { validators.InitLanguageValidator(nil) })
}
