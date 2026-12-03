// SPDX-License-Identifier: GPL-3.0-or-later

package handlers

import (
	"github.com/scribe-org/scribe-server/internal/catalog"
)

// catalogStore is the active publication store. It is configured at server
// startup. When nil (for example in isolated unit tests that stub the database
// function seams instead) the snapshot accessors behave as an empty catalog.
var catalogStore *catalog.Store

// ConfigureCatalog sets the publication store served by every language-related
// handler. All endpoints then read from one immutable snapshot per request.
func ConfigureCatalog(store *catalog.Store) {
	catalogStore = store
}

// acquireSnapshot pins the active snapshot for the duration of a request and
// returns it together with a release function. While pinned, a concurrent
// publication cannot reclaim the snapshot's pack directory. When no catalog or
// snapshot exists it returns nil and a no-op release, falling back to the
// legacy database-backed seams.
func acquireSnapshot() (*catalog.Snapshot, func()) {
	if catalogStore == nil {
		return nil, func() {}
	}
	return catalogStore.Acquire()
}

// snapshotLanguages returns the canonical codes of the active snapshot.
// It backs the getAvailableLanguages seam used by the handlers.
func snapshotLanguages() ([]string, error) {
	snapshot, release := acquireSnapshot()
	defer release()
	if snapshot == nil {
		return []string{}, nil
	}
	return snapshot.CodesList(), nil
}

// snapshotDataTypes returns the data types of one published language.
func snapshotDataTypes(lang string) ([]string, error) {
	snapshot, release := acquireSnapshot()
	defer release()
	if snapshot == nil {
		return []string{}, nil
	}
	language := snapshot.Language(lang)
	if language == nil {
		return []string{}, nil
	}
	dataTypes := make([]string, len(language.DataTypes))
	copy(dataTypes, language.DataTypes)
	return dataTypes, nil
}

// snapshotUpdatedAt returns the last modified date of a published language.
func snapshotUpdatedAt(lang string) (string, error) {
	snapshot, release := acquireSnapshot()
	defer release()
	if snapshot == nil {
		return "", nil
	}
	updatedAt, ok := snapshot.UpdatedAt(lang)
	if !ok {
		return "", nil
	}
	return updatedAt, nil
}

// snapshotTableData returns the schema and rows of one language data type.
func snapshotTableData(lang, dataType string) (map[string]any, error) {
	snapshot, release := acquireSnapshot()
	defer release()
	if snapshot == nil {
		return nil, nil
	}
	table, ok := snapshot.Table(lang, dataType)
	if !ok {
		return nil, nil
	}
	return map[string]any{
		"schema": table.Schema,
		"data":   table.Rows,
	}, nil
}

// snapshotVersions returns the version map of a published language.
func snapshotVersions(lang string) (map[string]string, error) {
	snapshot, release := acquireSnapshot()
	defer release()
	if snapshot == nil {
		return map[string]string{}, nil
	}
	versions := snapshot.Versions(lang)
	if versions == nil {
		return map[string]string{}, nil
	}
	return versions, nil
}
