// SPDX-License-Identifier: GPL-3.0-or-later

// Package snapshot provides immutable publish snapshots of the language list,
// per-language data versions and data contracts.
//
// A snapshot is collected as a single unit: either every part of it is
// collected successfully and the whole snapshot is published, or collection
// fails and the previously published snapshot keeps serving requests. All
// read endpoints serve from the same snapshot, so a language's version and its
// contract can never come from different collection batches.
package snapshot

import (
	"fmt"
	"sort"
	"time"
)

// Language is the information collected about a single language in a snapshot.
type Language struct {
	code      string
	dataTypes []string
	versions  map[string]string
}

// Code returns the language's ISO 639-1 code.
func (l Language) Code() string { return l.code }

// DataTypes returns the data types available for the language, in query order.
func (l Language) DataTypes() []string { return l.dataTypes }

// Versions returns the per-data-type version information of the language.
func (l Language) Versions() map[string]string { return l.versions }

// Contract is a data contract collected into a snapshot, already converted to JSON.
type Contract struct {
	lang string
	json []byte
}

// Lang returns the ISO 639-1 code of the contract's language.
func (c Contract) Lang() string { return c.lang }

// JSON returns the contract converted to indented JSON.
func (c Contract) JSON() []byte { return c.json }

// Snapshot is an immutable, point-in-time collection of all data served by the
// download endpoints. Instances are never modified after they are published.
type Snapshot struct {
	id        uint64
	createdAt time.Time
	languages []Language
	contracts []Contract
	archive   []byte
}

// ID returns the sequence number of the snapshot, starting at 1 for the first
// successful build and incrementing on every successful build.
func (s *Snapshot) ID() uint64 { return s.id }

// CreatedAt returns the time at which the snapshot was collected.
func (s *Snapshot) CreatedAt() time.Time { return s.createdAt }

// Languages returns the collected languages, sorted by language code.
func (s *Snapshot) Languages() []Language { return s.languages }

// Contracts returns the collected contracts, sorted by language code.
func (s *Snapshot) Contracts() []Contract { return s.contracts }

// Archive returns the deterministic zip archive built from the snapshot's
// contracts. Repeated requests for the same snapshot return identical bytes.
func (s *Snapshot) Archive() []byte { return s.archive }

// Language returns the collected language information and whether the language
// is part of the snapshot.
func (s *Snapshot) Language(lang string) (Language, bool) {
	for _, language := range s.languages {
		if language.code == lang {
			return language, true
		}
	}

	return Language{}, false
}

// ContractFor returns the collected contract for a language and whether it is
// part of the snapshot.
func (s *Snapshot) ContractFor(lang string) (Contract, bool) {
	for _, contract := range s.contracts {
		if contract.lang == lang {
			return contract, true
		}
	}

	return Contract{}, false
}

// Sources are the data sources a snapshot is collected from. The function
// fields default to the production database and file system, and can be
// replaced in tests to simulate failures or fixed data.
type Sources struct {
	// GetAvailableLanguages lists the language codes currently in the database.
	GetAvailableLanguages func() ([]string, error)
	// GetLanguageDataTypes lists the available data types for a language.
	GetLanguageDataTypes func(lang string) ([]string, error)
	// GetLanguageVersions returns the per-data-type version information of a language.
	GetLanguageVersions func(lang string) (map[string]string, error)
	// ContractsDir is the directory containing the YAML data contracts.
	ContractsDir string
	// Now returns the collection time. It defaults to time.Now.
	Now func() time.Time
}

// Build collects all languages, their data versions and all contracts into a
// new immutable snapshot. Collection is all-or-nothing: any failure (for
// example an unavailable database or a missing contracts directory) returns an
// error and no snapshot, so a published snapshot can never contain partial
// data. The contracts archive is built from the collected contracts and is part
// of the snapshot, so it is stable and never re-scanned from disk.
func Build(id uint64, sources Sources) (*Snapshot, error) {
	if sources.GetAvailableLanguages == nil || sources.GetLanguageDataTypes == nil || sources.GetLanguageVersions == nil {
		return nil, fmt.Errorf("snapshot sources are incomplete")
	}

	now := time.Now
	if sources.Now != nil {
		now = sources.Now
	}

	languages, err := collectLanguages(sources)
	if err != nil {
		return nil, err
	}

	contracts, err := LoadAllContracts(sources.ContractsDir)
	if err != nil {
		return nil, err
	}

	archive, err := buildContractsArchive(contracts)
	if err != nil {
		return nil, err
	}

	return &Snapshot{
		id:        id,
		createdAt: now(),
		languages: languages,
		contracts: contracts,
		archive:   archive,
	}, nil
}

// collectLanguages gathers the language list and the data types and versions
// of every language. A failure for any language fails the whole build.
func collectLanguages(sources Sources) ([]Language, error) {
	codes, err := sources.GetAvailableLanguages()
	if err != nil {
		return nil, fmt.Errorf("could not collect available languages: %w", err)
	}

	sort.Strings(codes)

	languages := make([]Language, 0, len(codes))
	for _, lang := range codes {
		dataTypes, err := sources.GetLanguageDataTypes(lang)
		if err != nil {
			return nil, fmt.Errorf("could not collect data types for %s: %w", lang, err)
		}

		versions, err := sources.GetLanguageVersions(lang)
		if err != nil {
			return nil, fmt.Errorf("could not collect versions for %s: %w", lang, err)
		}

		languages = append(languages, Language{
			code:      lang,
			dataTypes: dataTypes,
			versions:  versions,
		})
	}

	return languages, nil
}
