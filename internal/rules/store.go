package rules

import (
	"sync"
	"sync/atomic"
)

// Store holds the current rules Snapshot and swaps it atomically on
// successful reloads. A failed reload never touches the current snapshot, so
// scanners always keep the last known-good rule set
type Store struct {
	mu      sync.Mutex               // Serializes concurrent Reload calls
	current atomic.Pointer[Snapshot] // Current immutable snapshot, nil before the first successful load
}

// NewStore creates an empty Store (no snapshot loaded yet)
func NewStore() *Store {
	return &Store{}
}

// Current returns the latest committed snapshot, or nil if none was ever loaded.
// The returned pointer is never mutated — safe to use without locking
func (s *Store) Current() *Snapshot {
	return s.current.Load()
}

// Reload loads raw rule data from src and atomically publishes a new snapshot.
//
// Guarantees:
//   - On any error (source failure or invalid data) the previous snapshot is
//     kept untouched and the error is returned
//   - If the loaded content is identical to the current snapshot, nothing is
//     swapped and no new version is published
//   - The swap is a single atomic store: readers either see the whole old
//     snapshot or the whole new one, never a mix
func (s *Store) Reload(src SourceFunc) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := src()
	if err != nil {
		return err
	}

	snap, err := BuildSnapshot(data)
	if err != nil {
		return err
	}

	if cur := s.current.Load(); cur != nil && cur.Hash == snap.Hash {
		return nil // Content unchanged — keep the existing snapshot
	}

	if cur := s.current.Load(); cur != nil {
		snap.Version = cur.Version + 1
	} else {
		snap.Version = 1
	}

	s.current.Store(snap)
	return nil
}

// defaultStore is the process-wide rule store used by the scanner and the log analyzer
var defaultStore = NewStore()

// DefaultStore returns the process-wide rule store
func DefaultStore() *Store {
	return defaultStore
}

// Current returns the snapshot of the process-wide store (nil before first load)
func Current() *Snapshot {
	return defaultStore.Current()
}

// Reload reloads the process-wide store from src
func Reload(src SourceFunc) error {
	return defaultStore.Reload(src)
}
