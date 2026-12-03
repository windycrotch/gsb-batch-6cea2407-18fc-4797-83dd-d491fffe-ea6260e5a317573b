// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// managerTestSources returns sources that build successfully from temp contract files.
func managerTestSources(t *testing.T) Sources {
	t.Helper()
	return workingSources(t)
}

func TestManager_RefreshSuccessPublishesSnapshot(t *testing.T) {
	manager := NewManager(managerTestSources(t))

	_, err := manager.Current()
	require.ErrorIs(t, err, ErrNoSnapshot)

	result := manager.Refresh()
	require.Equal(t, StatusRefreshed, result.Status)
	require.NotNil(t, result.Snapshot)
	assert.Equal(t, uint64(1), result.Snapshot.ID())

	current, err := manager.Current()
	require.NoError(t, err)
	assert.Equal(t, result.Snapshot, current)

	// A second successful refresh publishes a new snapshot with a new ID.
	second := manager.Refresh()
	require.Equal(t, StatusRefreshed, second.Status)
	assert.Equal(t, uint64(2), second.Snapshot.ID())

	current, err = manager.Current()
	require.NoError(t, err)
	assert.Equal(t, uint64(2), current.ID())
}

func TestManager_RefreshFailureKeepsPreviousSnapshot(t *testing.T) {
	manager := NewManager(managerTestSources(t))

	first := manager.Refresh()
	require.Equal(t, StatusRefreshed, first.Status)
	original, err := manager.Current()
	require.NoError(t, err)

	t.Run("database failure", func(t *testing.T) {
		manager.SetSources(Sources{
			GetAvailableLanguages: func() ([]string, error) { return nil, errors.New("database unavailable") },
			GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
			GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
			ContractsDir:          t.TempDir(),
		})

		result := manager.Refresh()
		require.Equal(t, StatusFailed, result.Status)
		require.Error(t, result.Error)
		assert.Nil(t, result.Snapshot)

		current, err := manager.Current()
		require.NoError(t, err)
		assert.Equal(t, original.ID(), current.ID(), "the previous snapshot must still be published")
		assert.Equal(t, original.Archive(), current.Archive())
	})

	t.Run("missing contracts directory", func(t *testing.T) {
		sources := managerTestSources(t)
		sources.ContractsDir = t.TempDir() + string(filepath.Separator) + "missing"
		manager.SetSources(sources)

		result := manager.Refresh()
		require.Equal(t, StatusFailed, result.Status)
		require.Error(t, result.Error)

		current, err := manager.Current()
		require.NoError(t, err)
		assert.Equal(t, original.ID(), current.ID())
	})
}

// blockingSources builds sources whose language collection blocks on gate and
// signals on entered when collection starts.
func blockingSources(t *testing.T, gate, entered chan struct{}) Sources {
	t.Helper()

	return Sources{
		GetAvailableLanguages: func() ([]string, error) {
			entered <- struct{}{}
			<-gate
			return []string{"en"}, nil
		},
		GetLanguageDataTypes: func(string) ([]string, error) { return []string{"nouns"}, nil },
		GetLanguageVersions:  func(string) (map[string]string, error) { return map[string]string{}, nil },
		ContractsDir:         writeSnapshotContractFiles(t, map[string]string{"en.yaml": "nouns: {}\n"}),
	}
}

// dispatchRefreshes runs refreshCount Refresh calls concurrently, recording
// each result under the mutex. The first call is expected to be in flight.
func dispatchRefreshes(manager *Manager, refreshCount int, wg *sync.WaitGroup, mu *sync.Mutex, results []Result) {
	for i := range refreshCount {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			result := manager.Refresh()
			mu.Lock()
			results[index] = result
			mu.Unlock()
		}(i)
	}
}

// countResults tallies refresh result statuses under the given mutex.
func countResults(mu *sync.Mutex, results []Result) (refreshed, inProgress, failed int) {
	mu.Lock()
	defer mu.Unlock()
	for _, result := range results {
		switch result.Status {
		case StatusRefreshed:
			refreshed++
		case StatusInProgress:
			inProgress++
		case StatusFailed:
			failed++
		}
	}
	return refreshed, inProgress, failed
}

func TestManager_ConcurrentRefreshOnlyOneRuns(t *testing.T) {
	// gate blocks the in-flight collection until the test releases it.
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	manager := NewManager(blockingSources(t, gate, entered))

	var wg sync.WaitGroup
	var resultsMu sync.Mutex
	results := make([]Result, 5)

	dispatchRefreshes(manager, 5, &wg, &resultsMu, results)
	<-entered // Wait until the first refresh is inside collection.

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	// Before releasing the gate: zero refreshed, four in progress, none failed.
	require.Eventually(t, func() bool {
		_, inProgress, _ := countResults(&resultsMu, results)
		return inProgress == 4
	}, 2*time.Second, 10*time.Millisecond)

	refreshed, inProgress, failed := countResults(&resultsMu, results)
	assert.Zero(t, refreshed)
	assert.Equal(t, 4, inProgress)
	assert.Zero(t, failed)

	// Release the blocked collection so the first refresh completes.
	close(gate)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the first refresh did not complete after the gate was released")
	}

	refreshed, inProgress, failed = countResults(&resultsMu, results)
	assert.Equal(t, 1, refreshed, "exactly one refresh collected a snapshot")
	assert.Equal(t, 4, inProgress, "the other requests were not queued")
	assert.Zero(t, failed)

	current, err := manager.Current()
	require.NoError(t, err)
	assert.Equal(t, uint64(1), current.ID())
}

func TestManager_SequentialRefreshesAfterCompletion(t *testing.T) {
	manager := NewManager(managerTestSources(t))

	for range 3 {
		result := manager.Refresh()
		assert.Equal(t, StatusRefreshed, result.Status)
	}

	current, err := manager.Current()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), current.ID())
}

func TestManager_SetSourcesDoesNotAffectPublishedSnapshot(t *testing.T) {
	manager := NewManager(managerTestSources(t))
	result := manager.Refresh()
	require.Equal(t, StatusRefreshed, result.Status)
	before, err := manager.Current()
	require.NoError(t, err)

	manager.SetSources(Sources{
		GetAvailableLanguages: func() ([]string, error) { return nil, errors.New("broken") },
		GetLanguageDataTypes:  func(string) ([]string, error) { return nil, nil },
		GetLanguageVersions:   func(string) (map[string]string, error) { return nil, nil },
		ContractsDir:          t.TempDir(),
	})

	after, err := manager.Current()
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
