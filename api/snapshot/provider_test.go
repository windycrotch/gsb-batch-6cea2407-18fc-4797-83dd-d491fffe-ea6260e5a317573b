// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManager_ProviderResolvedOnEachRefresh verifies the provider is evaluated
// per refresh rather than once at construction, so late-loaded configuration
// changes are picked up.
func TestManager_ProviderResolvedOnEachRefresh(t *testing.T) {
	dir := writeSnapshotContractFiles(t, map[string]string{"en.yaml": "nouns: {}\n"})

	calls := 0
	provider := func() Sources {
		calls++
		return Sources{
			GetAvailableLanguages: func() ([]string, error) { return []string{"en"}, nil },
			GetLanguageDataTypes:  func(string) ([]string, error) { return []string{"nouns"}, nil },
			GetLanguageVersions:   func(string) (map[string]string, error) { return map[string]string{}, nil },
			ContractsDir:          dir,
		}
	}

	manager := NewManagerWithProvider(provider)

	require.Equal(t, snapshotResult(manager.Refresh()).Status, StatusRefreshed)
	require.Equal(t, snapshotResult(manager.Refresh()).Status, StatusRefreshed)
	assert.Equal(t, 2, calls, "the provider must be evaluated once per refresh")
}

// snapshotResult returns a result unchanged; it exists to keep call sites readable.
func snapshotResult(result Result) Result { return result }

// TestManager_NewManagerWrapsFixedSources verifies the fixed-source constructor
// behaves like a constant provider.
func TestManager_NewManagerWrapsFixedSources(t *testing.T) {
	sources := Sources{
		GetAvailableLanguages: func() ([]string, error) { return []string{"en"}, nil },
		GetLanguageDataTypes:  func(string) ([]string, error) { return []string{"nouns"}, nil },
		GetLanguageVersions:   func(string) (map[string]string, error) { return map[string]string{}, nil },
		ContractsDir:          writeSnapshotContractFiles(t, map[string]string{"en.yaml": "nouns: {}\n"}),
	}

	manager := NewManager(sources)
	result := manager.Refresh()
	require.Equal(t, StatusRefreshed, result.Status)

	// SetSources still works on managers created with fixed sources.
	manager.SetSources(Sources{
		GetAvailableLanguages: func() ([]string, error) { return nil, nil },
		GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
		GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
		ContractsDir:          t.TempDir(),
	})
	failed := manager.Refresh()
	assert.Equal(t, StatusFailed, failed.Status)
}
