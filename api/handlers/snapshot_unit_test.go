// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"testing"

	"github.com/scribe-org/scribe-server/api/snapshot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResetSnapshotManager restores a manager that has no published snapshot.
func TestResetSnapshotManager(t *testing.T) {
	original := SnapshotManager

	manager := buildTestSnapshot(t, snapshotSourcesConfig{
		languages:    []string{"en"},
		dataTypes:    map[string][]string{"en": {"nouns"}},
		versions:     map[string]map[string]string{"en": {"nouns_last_modified": "2026-10-20"}},
		contractsDir: writeContractFiles(t, map[string]string{"en.yaml": enContract}),
	})
	_, err := manager.Current()
	require.NoError(t, err)

	ResetSnapshotManager()

	// The reset manager serves no snapshot until a refresh succeeds.
	_, err = SnapshotManager.Current()
	require.ErrorIs(t, err, snapshot.ErrNoSnapshot)

	SnapshotManager = original
}

// TestLanguageCodesNilSnapshot covers the nil-snapshot branch of languageCodes.
func TestLanguageCodesNilSnapshot(t *testing.T) {
	assert.Nil(t, languageCodes(nil))
}
