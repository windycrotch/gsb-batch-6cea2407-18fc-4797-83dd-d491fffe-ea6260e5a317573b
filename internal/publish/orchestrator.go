// SPDX-License-Identifier: GPL-3.0-or-later

package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/scribe-org/scribe-server/internal/catalog"
)

// packSuffix is the suffix of SQLite language pack files.
const packSuffix = ".sqlite"

// languagePackRegex matches language data packs such as ENLanguageData.sqlite.
var languagePackRegex = catalog.LanguagePackRegex()

// ErrNothingToPublish is returned when a release directory contains no packs.
var ErrNothingToPublish = errors.New("no language packs found to publish")

// Release is one prepared publication: an ID plus the directory holding the
// freshly built SQLite pack files.
type Release struct {
	// ID uniquely identifies the publication (for example a data version).
	ID string
	// SourceDir contains the freshly built <LL>LanguageData.sqlite pack files.
	SourceDir string
}

// Result describes a completed publication.
type Result struct {
	// SnapshotID is the ID of the now-active snapshot.
	SnapshotID string
	// Codes are the canonical language codes contained in the snapshot.
	Codes []string
	// PackFiles are the pack file names served for the snapshot.
	PackFiles []string
	// Reused is true when an identical active publication made this a no-op.
	Reused bool
}

// Orchestrator runs atomic publications against a catalog store.
type Orchestrator struct {
	store    *catalog.Store
	workRoot string
	now      func() time.Time
}

// NewOrchestrator creates an orchestrator. workRoot holds staging directories
// and is created lazily; the catalog root of store holds the published state.
func NewOrchestrator(store *catalog.Store, workRoot string) *Orchestrator {
	return &Orchestrator{
		store:    store,
		workRoot: workRoot,
		now:      time.Now,
	}
}

// Publish copies the release packs into an isolated staging directory and
// publishes them as one atomic snapshot.
//
// The previous snapshot stays fully available until the new one is complete.
// On failure or context cancellation the staging area is removed and the
// previously active snapshot remains in force. Re-publishing the active ID is
// an idempotent no-op.
func (o *Orchestrator) Publish(ctx context.Context, release Release) (*Result, error) {
	if strings.TrimSpace(release.ID) == "" {
		return nil, fmt.Errorf("%w: release ID is required", catalog.ErrInvalidPublish)
	}
	if strings.TrimSpace(release.SourceDir) == "" {
		return nil, fmt.Errorf("%w: source directory is required", catalog.ErrInvalidPublish)
	}

	stagingDir := filepath.Join(o.workRoot, "staging-"+catalog.SafeName(release.ID))
	if err := os.RemoveAll(stagingDir); err != nil {
		return nil, fmt.Errorf("resetting staging directory: %w", err)
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating staging directory: %w", err)
	}
	cleanupStaging := func() { _ = os.RemoveAll(stagingDir) }

	packs, err := listLanguagePacks(release.SourceDir)
	if err != nil {
		cleanupStaging()
		return nil, err
	}
	if len(packs) == 0 {
		cleanupStaging()
		return nil, fmt.Errorf("%w in %s", ErrNothingToPublish, release.SourceDir)
	}

	// An identical active publication is an idempotent no-op: detect it before
	// doing any work so no duplicate snapshot entries or stale directories are
	// left behind.
	reused := false
	if current := o.store.Current(); current != nil && current.ID == release.ID {
		reused = true
	}

	// Copy into staging. A failure here never touches the active snapshot.
	for _, name := range packs {
		if err := ctx.Err(); err != nil {
			cleanupStaging()
			return nil, err
		}
		if err := copyFile(
			filepath.Join(release.SourceDir, name),
			filepath.Join(stagingDir, name),
		); err != nil {
			cleanupStaging()
			return nil, fmt.Errorf("staging pack %s: %w", name, err)
		}
	}

	snapshot, err := o.store.Publish(ctx, catalog.PublishRequest{
		ID:          release.ID,
		PublishedAt: o.now().UTC().Format(time.RFC3339),
		StagingDir:  stagingDir,
	})
	if err != nil {
		cleanupStaging()
		return nil, err
	}

	// The store removes its own staging area; remove the orchestrator's copy too.
	cleanupStaging()

	return &Result{
		SnapshotID: snapshot.ID,
		Codes:      snapshot.CodesList(),
		PackFiles:  snapshot.PackFiles(),
		Reused:     reused,
	}, nil
}

// listLanguagePacks returns the sorted language pack file names in a directory.
func listLanguagePacks(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("reading release directory %s: %w", dir, err)
	}

	seen := map[string]bool{}
	packs := make([]string, 0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, packSuffix) {
			continue
		}
		code := catalog.CodeFromPackFile(name)
		if code == "" {
			// Non-language SQLite files (e.g. translation packs) are ignored.
			continue
		}
		if seen[code] {
			return nil, fmt.Errorf("%w: multiple packs resolve to language %q", catalog.ErrInvalidPublish, code)
		}
		seen[code] = true
		packs = append(packs, name)
	}
	sort.Strings(packs)
	return packs, nil
}

// BootstrapID is the snapshot ID used when importing a pre-catalog packs
// directory for the first time.
const BootstrapID = "legacy-import"

// Bootstrap publishes the language packs already present in a legacy packs
// directory when the store has no active snapshot yet. It is an upgrade path so
// existing deployments keep serving their current data after the catalog is
// introduced. It reports whether an import actually happened. A missing legacy
// directory or one without language packs is a no-op.
func Bootstrap(store *catalog.Store, workRoot, legacyDir string) (bool, error) {
	if store.Current() != nil {
		return false, nil
	}

	packs, err := listLanguagePacks(legacyDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if len(packs) == 0 {
		return false, nil
	}

	orchestrator := NewOrchestrator(store, workRoot)
	if _, err := orchestrator.Publish(context.Background(), Release{
		ID:        BootstrapID,
		SourceDir: legacyDir,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// copyFile copies a single file, creating parent directories.
func copyFile(src, dst string) error {
	return catalog.CopyFile(src, dst)
}
