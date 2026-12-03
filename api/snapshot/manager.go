// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"errors"
	"sync"
	"time"

	"github.com/scribe-org/scribe-server/database"
	"github.com/spf13/viper"
)

// Status is the outcome of a snapshot refresh request.
type Status string

const (
	// StatusRefreshed means a new snapshot was collected and published.
	StatusRefreshed Status = "refreshed"
	// StatusInProgress means another refresh is already running, so the
	// request did not start a new collection and did not queue.
	StatusInProgress Status = "in_progress"
	// StatusFailed means collection failed and the previous snapshot, if any,
	// is still being served unchanged.
	StatusFailed Status = "failed"
)

// ErrNoSnapshot is returned by Current before the first successful build.
var ErrNoSnapshot = errors.New("no publish snapshot is available")

// Result describes what happened when a refresh was requested.
type Result struct {
	// Status is the outcome of the refresh request.
	Status Status
	// Snapshot is the newly published snapshot when Status is StatusRefreshed,
	// otherwise it is nil.
	Snapshot *Snapshot
	// Error is the collection error when Status is StatusFailed, otherwise nil.
	Error error
}

// SourceProvider resolves the sources to collect a snapshot from. It is
// evaluated on every refresh so configuration that is loaded after package
// initialization, such as the contracts directory, is read lazily instead of
// being captured once at startup.
type SourceProvider func() Sources

// Manager owns the currently published snapshot and serializes refreshes.
// While a refresh is running, read requests keep being served from the
// previous snapshot and concurrent refresh requests get an explicit
// "in progress" result instead of queuing.
type Manager struct {
	mu       sync.RWMutex
	current  *Snapshot
	provider SourceProvider

	refreshMu sync.Mutex
	nextID    uint64
}

// NewManager creates a Manager that collects snapshots from fixed sources.
func NewManager(sources Sources) *Manager {
	return &Manager{provider: func() Sources { return sources }}
}

// NewManagerWithProvider creates a Manager that resolves its sources through
// the given provider on every refresh.
func NewManagerWithProvider(provider SourceProvider) *Manager {
	return &Manager{provider: provider}
}

// DefaultSources returns the production snapshot sources: the database query
// functions and the contracts directory from the configuration. It is read
// afresh on each call so it reflects the configuration loaded at startup.
func DefaultSources() Sources {
	return Sources{
		GetAvailableLanguages: database.GetAvailableLanguages,
		GetLanguageDataTypes:  database.GetLanguageDataTypes,
		GetLanguageVersions:   database.GetLanguageVersions,
		ContractsDir:          viper.GetString("contractsDir"),
		Now:                   time.Now,
	}
}

// SetSources replaces the data sources used by future refreshes. It does not
// affect the snapshot that is currently published. This is mainly used in tests.
func (m *Manager) SetSources(sources Sources) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.provider = func() Sources { return sources }
}

// Refresh collects and publishes a new snapshot.
//
// At most one refresh runs at a time: if another refresh is already in
// progress, the call immediately returns StatusInProgress without collecting
// anything or waiting. On success the new snapshot is published atomically and
// the old one stops serving only at the swap point. On failure the previously
// published snapshot is retained unchanged and the error is returned with
// StatusFailed.
func (m *Manager) Refresh() Result {
	if !m.refreshMu.TryLock() {
		return Result{Status: StatusInProgress}
	}
	defer m.refreshMu.Unlock()

	m.mu.Lock()
	provider := m.provider
	m.nextID++
	id := m.nextID
	m.mu.Unlock()

	next, err := Build(id, provider())
	if err != nil {
		return Result{Status: StatusFailed, Error: err}
	}

	m.mu.Lock()
	m.current = next
	m.mu.Unlock()

	return Result{Status: StatusRefreshed, Snapshot: next}
}

// Current returns the snapshot that is currently published. It returns
// ErrNoSnapshot before the first successful build so callers can distinguish
// "not ready yet" from other failures.
func (m *Manager) Current() (*Snapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.current == nil {
		return nil, ErrNoSnapshot
	}

	return m.current, nil
}
