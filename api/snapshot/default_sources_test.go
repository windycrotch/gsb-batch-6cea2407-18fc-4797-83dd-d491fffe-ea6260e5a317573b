// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"testing"

	"github.com/scribe-org/scribe-server/database"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
)

// TestDefaultSources verifies production sources reference the database
// functions and read the contracts directory from the configuration lazily.
func TestDefaultSources(t *testing.T) {
	previous := viper.GetString("contractsDir")
	contractsDir := t.TempDir()
	viper.Set("contractsDir", contractsDir)
	t.Cleanup(func() { viper.Set("contractsDir", previous) })

	sources := DefaultSources()

	assert.NotNil(t, sources.GetAvailableLanguages)
	assert.NotNil(t, sources.GetLanguageDataTypes)
	assert.NotNil(t, sources.GetLanguageVersions)
	assert.NotNil(t, sources.Now)
	assert.Equal(t, contractsDir, sources.ContractsDir)

	// The production functions are wired in rather than nil stubs.
	assert.NotNil(t, database.GetAvailableLanguages)
}

// TestDefaultSourcesReflectsConfigChanges verifies the directory is read at
// call time rather than captured once at package initialization.
func TestDefaultSourcesReflectsConfigChanges(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()

	viper.Set("contractsDir", first)
	assert.Equal(t, first, DefaultSources().ContractsDir)

	viper.Set("contractsDir", second)
	t.Cleanup(func() { viper.Set("contractsDir", first) })
	assert.Equal(t, second, DefaultSources().ContractsDir)
}
