// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// ErrInvalidPublish is returned when a publish request is malformed.
var ErrInvalidPublish = errors.New("invalid publish request")

// Store owns the published snapshots and makes each publication atomic.
//
// Readers always observe a complete snapshot: the current snapshot pointer is
// swapped in a single operation while holding the write lock, and every
// snapshot value is immutable once published. A failed or cancelled publish is
// rolled back before the lock is released, leaving the previously active
// snapshot fully available.
type Store struct {
	root string

	// mu guards current and retired. It is held only for the short visibility
	// switch, never while packs are copied or parsed, so reads are not blocked
	// by an in-progress publication.
	mu      sync.RWMutex
	current *Snapshot
	// retired holds superseded snapshots that still have in-flight readers and
	// therefore cannot be deleted yet.
	retired []*Snapshot

	// publishMu serializes whole publications so their build directories cannot
	// collide. It does not block readers.
	publishMu    sync.Mutex
	buildCounter int
}

// NewStore creates a store rooted at root. The root and its snapshot
// directories are created lazily on publish.
func NewStore(root string) *Store {
	return &Store{root: root}
}

// snapshotsDir is the directory containing one subdirectory per publication.
func (s *Store) snapshotsDir() string {
	return filepath.Join(s.root, "snapshots")
}

// currentPointerPath is the location of the active-snapshot pointer.
func (s *Store) currentPointerPath() string {
	return filepath.Join(s.root, currentLinkName)
}

// Current returns the active snapshot. The returned value is immutable and may
// be used without holding any lock. It returns nil before the first successful
// publish. For work that touches the snapshot's on-disk packs (for example an
// HTTP request), prefer Acquire so the directory cannot be reclaimed mid-read.
func (s *Store) Current() *Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.current
}

// Acquire returns the active snapshot together with a release function. The
// snapshot's directory is guaranteed to remain on disk until release is
// called, so a request can read its packs safely even if another publication
// completes in the meantime. When no snapshot is published it returns nil and
// a no-op release.
//
// The store lock is released before this method returns: only the snapshot's
// own lifecycle reference keeps it alive, so holding an acquired snapshot does
// not block a concurrent publication's brief visibility switch.
func (s *Store) Acquire() (*Snapshot, func()) {
	s.mu.RLock()
	snapshot := s.current
	if snapshot == nil {
		s.mu.RUnlock()
		return nil, func() {}
	}

	snapshot.lifecycle.acquire()
	s.mu.RUnlock()

	return snapshot, func() { s.releaseSnapshot(snapshot) }
}

// releaseSnapshot decrements a snapshot's reader count and removes its
// directory if it was already superseded and this was the last reader. It is
// only called from a request's release function, which never holds the store
// lock.
func (s *Store) releaseSnapshot(snapshot *Snapshot) {
	if snapshot == nil || snapshot.lifecycle == nil {
		return
	}
	if !snapshot.lifecycle.release() || snapshot.dir == "" {
		return
	}

	// Last reader of a doomed snapshot: its directory can finally be reclaimed.
	_ = removeAll(snapshot.dir)

	s.mu.Lock()
	for i, retired := range s.retired {
		if retired == snapshot {
			s.retired = append(s.retired[:i], s.retired[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

// retireSnapshotLocked marks a snapshot superseded. It must be called with the
// store write lock held (for example from Publish). Its directory is deleted at
// once when no readers remain, otherwise deletion is deferred to the last
// release.
func (s *Store) retireSnapshotLocked(snapshot *Snapshot) {
	if snapshot == nil || snapshot.lifecycle == nil || snapshot.dir == "" {
		return
	}

	if snapshot.lifecycle.markDoomed() {
		_ = removeAll(snapshot.dir)
		return
	}

	// Readers are still active: retain it so the directory survives until the
	// last release and isn't reaped by orphan cleanup.
	s.retired = append(s.retired, snapshot)
}

// Load restores the active snapshot from the catalog root. It is intended for
// process startup. A missing pointer simply yields an empty store.
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Publications never run concurrently with startup, so clear crash residue.
	s.cleanupInterruptedBuilds()

	pointer := s.currentPointerPath()
	target, err := readLink(s.root, pointer)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.current = nil
			return nil
		}
		return fmt.Errorf("resolving catalog pointer: %w", err)
	}

	manifestPath := filepath.Join(target, manifestFileName)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return fmt.Errorf("reading snapshot manifest: %w", err)
	}

	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("parsing snapshot manifest: %w", err)
	}
	if manifest.ManifestVersion != ManifestVersion {
		return fmt.Errorf("unsupported manifest version %d", manifest.ManifestVersion)
	}

	snapshot := s.snapshotFromManifest(&manifest, target)
	snapshot.lifecycle = &snapshotLifecycle{}
	if err := s.verifyPacks(snapshot); err != nil {
		return err
	}

	s.current = snapshot

	// Remove directories from interrupted publications that never became active,
	// including partially built snapshot directories from a crashed process.
	return s.cleanupOrphanedSnapshotsLocked(snapshot)
}

// cleanupInterruptedBuilds removes hidden ".build-*" directories left by a
// publication that terminated before its build directory was renamed into
// place. It is safe to call at startup when no publication is running.
func (s *Store) cleanupInterruptedBuilds() {
	entries, err := os.ReadDir(s.snapshotsDir())
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), ".build-") {
			_ = removeAll(filepath.Join(s.snapshotsDir(), entry.Name()))
		}
	}
}

// snapshotFromManifest converts a persisted manifest back into a Snapshot.
func (s *Store) snapshotFromManifest(manifest *Manifest, dir string) *Snapshot {
	codes := make([]string, 0, len(manifest.Languages))
	for code := range manifest.Languages {
		codes = append(codes, code)
	}
	sort.Strings(codes)

	return &Snapshot{
		ID:          manifest.ID,
		PublishedAt: manifest.PublishedAt,
		Languages:   manifest.Languages,
		Codes:       codes,
		dir:         dir,
	}
}

// verifyPacks ensures every pack named in a snapshot exists on disk.
func (s *Store) verifyPacks(snapshot *Snapshot) error {
	for _, code := range snapshot.Codes {
		path := snapshot.PackPath(code)
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("pack for %q is missing: %w", code, err)
		}
	}
	return nil
}

// Publish atomically publishes the packs prepared in req.StagingDir.
//
// It is safe for concurrent use: publications are serialized, and concurrent
// readers keep observing the previous snapshot until the new one is fully
// ready. Publishing the same ID as the active snapshot is a no-op and never
// creates duplicate entries. A failure or context cancellation rolls the
// publication back, removes its temporary files and leaves the active snapshot
// untouched.
func (s *Store) Publish(ctx context.Context, req PublishRequest) (*Snapshot, error) {
	if err := validateRequest(req); err != nil {
		return nil, err
	}

	// Serialize whole publications (build + swap) without blocking readers.
	s.publishMu.Lock()
	defer s.publishMu.Unlock()

	// Remove build directories from a previously crashed process.
	s.cleanupInterruptedBuilds()

	// Fast idempotency check without touching the build phase.
	if current := s.Current(); current != nil && current.ID == req.ID {
		return current, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Build the new snapshot in an isolated directory while holding no read/write
	// lock on the store, so concurrent readers keep serving the previous snapshot.
	buildDir, snapshot, err := s.buildSnapshot(ctx, req)
	if err != nil {
		return nil, err
	}

	// Short critical section: atomically switch the visible pointer and retire
	// the previous snapshot. Readers either fully observe the old or the new one.
	return s.swapSnapshot(req, buildDir, snapshot)
}

// buildSnapshot copies and parses the release packs into a private build
// directory and returns the ready (but not yet active) snapshot. It never
// mutates the active snapshot, so any failure simply discards the build.
func (s *Store) buildSnapshot(ctx context.Context, req PublishRequest) (string, *Snapshot, error) {
	s.buildCounter++
	buildDir := filepath.Join(s.snapshotsDir(),
		fmt.Sprintf(".build-%s-%d", safeName(req.ID), s.buildCounter))

	rollback := func(cause error) (string, *Snapshot, error) {
		_ = removeAll(buildDir)
		return "", nil, cause
	}

	if err := ensureDir(buildDir); err != nil {
		return rollback(fmt.Errorf("creating build directory: %w", err))
	}

	packFiles, err := listPackFiles(req.StagingDir)
	if err != nil {
		return rollback(fmt.Errorf("reading staging directory: %w", err))
	}
	if len(packFiles) == 0 {
		return rollback(fmt.Errorf("%w: no language packs in %s", ErrInvalidPublish, req.StagingDir))
	}

	for _, name := range packFiles {
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		if err := copyFile(
			filepath.Join(req.StagingDir, name),
			filepath.Join(buildDir, name),
		); err != nil {
			return rollback(fmt.Errorf("copying pack %s: %w", name, err))
		}
	}

	if err := ctx.Err(); err != nil {
		return rollback(ctx.Err())
	}

	snapshot, err := loadSnapshotFromDir(buildDir, req.ID, req.PublishedAt)
	if err != nil {
		return rollback(fmt.Errorf("building snapshot: %w", err))
	}
	snapshot.lifecycle = &snapshotLifecycle{}

	manifest, err := json.MarshalIndent(snapshot.toManifest(), "", "  ")
	if err != nil {
		return rollback(fmt.Errorf("encoding manifest: %w", err))
	}
	if err := writeFileAtomic(filepath.Join(buildDir, manifestFileName), manifest); err != nil {
		return rollback(fmt.Errorf("writing manifest: %w", err))
	}

	if err := ctx.Err(); err != nil {
		return rollback(ctx.Err())
	}

	return buildDir, snapshot, nil
}

// swapSnapshot performs the brief, locked activation of a built snapshot. The
// build directory is renamed into its final location, the on-disk pointer is
// switched atomically, and then the in-memory pointer and retired set are
// updated. A failure leaves the previous snapshot active.
func (s *Store) swapSnapshot(req PublishRequest, buildDir string, snapshot *Snapshot) (*Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Re-check idempotency under the lock: an identical publication may have won.
	if s.current != nil && s.current.ID == req.ID {
		_ = removeAll(buildDir)
		return s.current, nil
	}

	targetDir := filepath.Join(s.snapshotsDir(), safeName(req.ID))
	// A stale directory with the same ID is replaced by the fresh build.
	if err := removeAll(targetDir); err != nil {
		return nil, fmt.Errorf("preparing snapshot directory: %w", err)
	}
	if err := os.Rename(buildDir, targetDir); err != nil {
		return nil, fmt.Errorf("activating snapshot directory: %w", err)
	}
	snapshot.dir = targetDir

	// Single visibility switch on disk: until this succeeds every reader still
	// sees the previous snapshot through the persisted pointer.
	pointerTarget := filepath.Join("snapshots", safeName(req.ID))
	if err := replaceLink(s.currentPointerPath(), pointerTarget); err != nil {
		return nil, fmt.Errorf("activating snapshot: %w", err)
	}

	previous := s.current
	s.current = snapshot

	_ = removeGlob(filepath.Join(s.root, "*.tmp"))
	_ = removeGlob(filepath.Join(s.root, "*.linktmp"))

	// Retire the previous snapshot: its directory is deleted immediately when no
	// request is reading it, or once the last in-flight request releases it.
	if previous != nil && previous.dir != snapshot.dir {
		s.retireSnapshotLocked(previous)
	}
	// Remove any other stale snapshot directories left by an interrupted run.
	_ = s.cleanupOrphanedSnapshotsLocked(snapshot)

	return snapshot, nil
}

// validateRequest checks the required fields of a publish request.
func validateRequest(req PublishRequest) error {
	if strings.TrimSpace(req.ID) == "" {
		return fmt.Errorf("%w: snapshot ID is required", ErrInvalidPublish)
	}
	if strings.TrimSpace(req.PublishedAt) == "" {
		return fmt.Errorf("%w: published-at timestamp is required", ErrInvalidPublish)
	}
	if strings.TrimSpace(req.StagingDir) == "" {
		return fmt.Errorf("%w: staging directory is required", ErrInvalidPublish)
	}
	if info, err := os.Stat(req.StagingDir); err != nil || !info.IsDir() {
		return fmt.Errorf("%w: staging directory %s is not accessible", ErrInvalidPublish, req.StagingDir)
	}
	return nil
}

// listPackFiles returns the sorted language pack file names in a directory.
func listPackFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	files := make([]string, 0)
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		code := codeFromPackFile(name)
		if code == "" {
			continue
		}
		if seen[code] {
			return nil, fmt.Errorf("multiple packs resolve to language code %q", code)
		}
		seen[code] = true
		files = append(files, name)
	}
	sort.Strings(files)
	return files, nil
}

// cleanupOrphanedSnapshotsLocked removes snapshot directories that are neither
// the active snapshot nor a retired snapshot still serving in-flight readers.
// They can only exist after an interrupted process; under normal operation every
// superseded snapshot is retired through its lifecycle. The store write lock
// must be held when calling this method.
func (s *Store) cleanupOrphanedSnapshotsLocked(active *Snapshot) error {
	entries, err := os.ReadDir(s.snapshotsDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		// Hidden build directories are handled by cleanupInterruptedBuilds.
		if strings.HasPrefix(entry.Name(), ".build-") {
			continue
		}
		dir := filepath.Join(s.snapshotsDir(), entry.Name())
		if active != nil && dir == active.dir {
			continue
		}
		// Keep directories belonging to a retired snapshot with live readers.
		retained := false
		for _, snapshot := range s.retired {
			if snapshot.dir == dir {
				retained = true
				break
			}
		}
		if retained {
			continue
		}
		_ = removeAll(dir)
	}
	return nil
}

// removeGlob removes every path matching a glob pattern, ignoring missing ones.
func removeGlob(pattern string) error {
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return err
	}
	for _, match := range matches {
		_ = removeAll(match)
	}
	return nil
}

// safeName turns a snapshot ID into a single safe path component.
func safeName(id string) string {
	var builder strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			builder.WriteRune(r)
		default:
			builder.WriteRune('_')
		}
	}
	name := builder.String()
	if name == "" || name == "." || name == ".." {
		return "snapshot"
	}
	return name
}

// SafeName turns a snapshot ID into a single safe path component.
func SafeName(id string) string {
	return safeName(id)
}
