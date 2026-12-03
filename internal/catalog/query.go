// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import "strings"

// statDataTypes are the data types exposed in language statistics, in order.
var statDataTypes = []string{"nouns", "verbs", "prepositions", "profanity"}

// requiredStatDataTypes must both exist for a language to have statistics.
var requiredStatDataTypes = []string{"nouns", "verbs"}

// LanguageInfo is the catalog projection of one language for the list endpoint.
type LanguageInfo struct {
	Code      string
	DataTypes []string
}

// Statistics holds the entry counts of a language. Optional data types leave
// their pointer nil.
type Statistics struct {
	Code         string
	Nouns        *int
	Verbs        *int
	Prepositions *int
	Profanity    *int
}

// LanguageInfos returns the languages of a snapshot in canonical code order.
// The nil snapshot yields an empty list rather than an error.
func (s *Snapshot) LanguageInfos() []LanguageInfo {
	infos := []LanguageInfo{}
	if s == nil {
		return infos
	}

	for _, code := range s.Codes {
		lang := s.Languages[code]
		dataTypes := make([]string, len(lang.DataTypes))
		copy(dataTypes, lang.DataTypes)
		infos = append(infos, LanguageInfo{Code: lang.Code, DataTypes: dataTypes})
	}
	return infos
}

// Codes returns the canonical language codes of a snapshot.
func (s *Snapshot) CodesList() []string {
	if s == nil {
		return []string{}
	}

	codes := make([]string, len(s.Codes))
	copy(codes, s.Codes)
	return codes
}

// Table returns the data of one data type for a language (case-insensitive
// code). It returns false when the language or data type is not published.
func (s *Snapshot) Table(code, dataType string) (TableData, bool) {
	lang := s.Language(code)
	if lang == nil {
		return TableData{}, false
	}

	table, ok := lang.Tables[strings.ToLower(dataType)]
	return table, ok
}

// Versions returns the last-modified map of a language (case-insensitive code),
// or nil when the language is not published.
func (s *Snapshot) Versions(code string) map[string]string {
	lang := s.Language(code)
	if lang == nil {
		return nil
	}

	versions := make(map[string]string, len(lang.Versions))
	for key, value := range lang.Versions {
		versions[key] = value
	}
	return versions
}

// UpdatedAt returns the most recent data date of a language.
func (s *Snapshot) UpdatedAt(code string) (string, bool) {
	lang := s.Language(code)
	if lang == nil {
		return "", false
	}
	return lang.UpdatedAt, true
}

// Statistics computes the entry counts for a language (case-insensitive code).
// It returns nil for unpublished languages and for languages missing one of
// the required data types, matching the historical statistics contract.
func (s *Snapshot) Statistics(code string) *Statistics {
	lang := s.Language(code)
	if lang == nil {
		return nil
	}

	for _, required := range requiredStatDataTypes {
		if _, ok := lang.Tables[required]; !ok {
			return nil
		}
	}

	stats := &Statistics{Code: lang.Code}
	for _, dataType := range statDataTypes {
		table, ok := lang.Tables[dataType]
		if !ok {
			continue
		}
		count := len(table.Rows)
		switch dataType {
		case "nouns":
			stats.Nouns = &count
		case "verbs":
			stats.Verbs = &count
		case "prepositions":
			stats.Prepositions = &count
		case "profanity":
			stats.Profanity = &count
		}
	}
	return stats
}

// AllStatistics returns statistics for every eligible language, ordered by
// canonical code. Languages without the required data types are skipped.
func (s *Snapshot) AllStatistics() []Statistics {
	all := []Statistics{}
	if s == nil {
		return all
	}

	for _, code := range s.Codes {
		if stats := s.Statistics(code); stats != nil {
			all = append(all, *stats)
		}
	}
	return all
}
