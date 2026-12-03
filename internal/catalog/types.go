// SPDX-License-Identifier: GPL-3.0-or-later

// Package catalog implements the observable, atomic publish snapshots served by the
// language list, language data, version, statistics and SQLite pack endpoints.
//
// A snapshot is an immutable, self-contained description of one publication:
// every language it contains, its SQLite pack file, its data tables and their
// contents. Readers always observe a whole snapshot — either the previous one or
// the newly published one — never a partially updated mix.
package catalog

import (
	"regexp"
	"sort"
	"strings"
	"sync"
)

// ManifestVersion is the version of the on-disk snapshot manifest format.
const ManifestVersion = 1

// manifestFileName is the file stored inside every snapshot directory.
const manifestFileName = "snapshot.json"

// currentLinkName is the relative link/file recording which snapshot is active.
const currentLinkName = "current"

// packSuffix is the suffix of SQLite language pack file names.
const packSuffix = ".sqlite"

// languageDataPrefix is the prefix of SQLite language pack file names.
const languageDataPrefix = "LanguageData"

// LanguagePackRegex matches language data pack files such as ENLanguageData.sqlite.
var languagePackRegex = regexp.MustCompile(`^([A-Za-z]{2})LanguageData\.sqlite$`)

// LanguagePackRegex returns the regular expression matching language data
// pack file names.
func LanguagePackRegex() *regexp.Regexp { return languagePackRegex }

// CodeFromPackFile returns the canonical language code of a pack file, or an
// empty string if the file name is not a language data pack.
func CodeFromPackFile(name string) string {
	return codeFromPackFile(name)
}

// TableData is one data type table of a language snapshot.
type TableData struct {
	// Schema maps column names to their declared column types.
	Schema map[string]string `json:"schema"`
	// Rows holds the table rows as column/value maps.
	Rows []map[string]any `json:"rows"`
}

// LanguageSnapshot is the immutable state of one language inside a snapshot.
type LanguageSnapshot struct {
	// Code is the canonical lowercase ISO 639-1 language code (e.g. "en").
	Code string `json:"code"`
	// PackFile is the SQLite pack file name served for the language (e.g. "ENLanguageData.sqlite").
	PackFile string `json:"pack_file"`
	// Tables maps lowercase data types (e.g. "nouns") to their data.
	Tables map[string]TableData `json:"tables"`
	// DataTypes are the sorted lowercase data types available for the language.
	DataTypes []string `json:"data_types"`
	// Versions maps "<dataType>_last_modified" keys to their last modified value.
	Versions map[string]string `json:"versions"`
	// UpdatedAt is the most recent last modified date (YYYY-MM-DD) across data types.
	UpdatedAt string `json:"updated_at"`
}

// Snapshot is one immutable publication. A nil pointer represents the empty
// snapshot served before the first successful publish.
type Snapshot struct {
	// ID uniquely identifies this publication.
	ID string `json:"id"`
	// PublishedAt records when the snapshot was published (RFC 3339).
	PublishedAt string `json:"published_at"`
	// Languages maps canonical lowercase language codes to their snapshot data.
	Languages map[string]*LanguageSnapshot `json:"languages"`
	// Codes are the sorted canonical language codes contained in the snapshot.
	Codes []string `json:"codes"`
	// dir is the on-disk directory holding this snapshot's pack files.
	dir string

	// lifecycle tracks active readers so the on-disk directory is only removed
	// once every request that acquired the snapshot has finished. It is not
	// serialized.
	lifecycle *snapshotLifecycle
}

// snapshotLifecycle reference-counts the readers of a snapshot. A snapshot
// that has been superseded is marked doomed; its directory is deleted as soon
// as the last reader releases it, guaranteeing in-flight requests keep working.
type snapshotLifecycle struct {
	mu     sync.Mutex
	refs   int
	doomed bool
}

// acquire records one more active reader.
func (l *snapshotLifecycle) acquire() {
	l.mu.Lock()
	l.refs++
	l.mu.Unlock()
}

// release removes one reader and reports whether the snapshot is doomed and now
// has no readers left, meaning its directory can safely be deleted.
func (l *snapshotLifecycle) release() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.refs--
	return l.doomed && l.refs == 0
}

// markDoomed marks the snapshot superseded and reports whether it has no
// readers, in which case the caller may delete its directory immediately.
func (l *snapshotLifecycle) markDoomed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.doomed = true
	return l.refs == 0
}

// Manifest is the on-disk representation of a snapshot.
type Manifest struct {
	ManifestVersion int                          `json:"manifest_version"`
	ID              string                       `json:"id"`
	PublishedAt     string                       `json:"published_at"`
	Languages       map[string]*LanguageSnapshot `json:"languages"`
	Codes           []string                     `json:"codes"`
}

// PublishRequest describes a publication to make atomically visible.
type PublishRequest struct {
	// ID uniquely identifies this publication (e.g. a data version).
	ID string
	// PublishedAt records the publication time (RFC 3339).
	PublishedAt string
	// StagingDir contains the SQLite pack files to publish, one per language.
	StagingDir string
}

// normalizeCode returns the canonical lowercase form of a language code.
func normalizeCode(code string) string {
	return strings.ToLower(strings.TrimSpace(code))
}

// codeFromPackFile returns the canonical language code of a pack file,
// or an empty string if the file name is not a language data pack.
func codeFromPackFile(name string) string {
	matches := languagePackRegex.FindStringSubmatch(name)
	if len(matches) != 2 {
		return ""
	}

	return normalizeCode(matches[1])
}

// HasLanguage reports whether the snapshot contains a language, matching the
// code case-insensitively.
func (s *Snapshot) HasLanguage(code string) bool {
	if s == nil {
		return false
	}

	_, ok := s.Languages[normalizeCode(code)]
	return ok
}

// Language returns the language snapshot for a code (case-insensitive), or nil.
func (s *Snapshot) Language(code string) *LanguageSnapshot {
	if s == nil {
		return nil
	}

	return s.Languages[normalizeCode(code)]
}

// Dir returns the on-disk directory of the snapshot.
func (s *Snapshot) Dir() string {
	if s == nil {
		return ""
	}

	return s.dir
}

// PackFiles returns the sorted SQLite pack file names contained in the snapshot.
func (s *Snapshot) PackFiles() []string {
	if s == nil {
		return []string{}
	}

	files := make([]string, 0, len(s.Codes))
	for _, code := range s.Codes {
		files = append(files, s.Languages[code].PackFile)
	}
	sort.Strings(files)

	return files
}

// PackPath returns the on-disk path of a language's pack file (case-insensitive),
// or an empty string if the snapshot does not contain the language.
func (s *Snapshot) PackPath(code string) string {
	lang := s.Language(code)
	if lang == nil || s.dir == "" {
		return ""
	}

	return joinPath(s.dir, lang.PackFile)
}

// toManifest converts a snapshot to its on-disk representation.
func (s *Snapshot) toManifest() Manifest {
	return Manifest{
		ManifestVersion: ManifestVersion,
		ID:              s.ID,
		PublishedAt:     s.PublishedAt,
		Languages:       s.Languages,
		Codes:           s.Codes,
	}
}
