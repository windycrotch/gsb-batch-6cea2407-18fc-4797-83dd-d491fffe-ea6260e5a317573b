// SPDX-License-Identifier: GPL-3.0-or-later

// Package validators provides shared, reusable validators across the application.
package validators

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

var (
	supportedLanguagesMap = map[string]bool{}
	mu                    sync.RWMutex
)

// InitLanguageValidator initializes the list of supported languages.
// This should be called once during server startup.
func InitLanguageValidator(langs []string) {
	mu.Lock()
	defer mu.Unlock()

	supportedLanguagesMap = make(map[string]bool)
	for _, lang := range langs {
		supportedLanguagesMap[lang] = true
	}
}

// IsWellFormedLanguageCode checks the ISO 639-1 shape of a language code
// (exactly two lowercase ASCII letters) without consulting the configured
// support map. Whether the language is published is decided separately against
// the active snapshot, so a well-formed but unpublished code yields 404 rather
// than being conflated with a malformed code.
func IsWellFormedLanguageCode(lang string) bool {
	return len(lang) == 2 && lang == strings.ToLower(lang) &&
		lang[0] >= 'a' && lang[0] <= 'z' &&
		lang[1] >= 'a' && lang[1] <= 'z'
}

// IsValidLanguageCode checks if the language code is a valid ISO 639-1 code
// and that it is among the supported languages.
func IsValidLanguageCode(lang string) bool {
	if !IsWellFormedLanguageCode(lang) {
		return false
	}

	mu.RLock()
	defer mu.RUnlock()

	return supportedLanguagesMap[lang]
}

// SanitizeLanguageCode ensures language code is safe for table name construction.
func SanitizeLanguageCode(lang string) string {
	if !IsValidLanguageCode(lang) {
		return ""
	}
	// Convert to uppercase for table name prefix.
	return strings.ToUpper(lang)
}

// IsLanguageSupported checks if a language exists in the provided list.
func IsLanguageSupported(lang string, availableLanguages []string) bool {
	return slices.Contains(availableLanguages, lang)
}

// IsValidTranslationLangCode checks if a language code is valid for translation endpoints.
// Accepts 2–4 lowercase ASCII letters (e.g. "bn", "de", "dag", "pnb").
func IsValidTranslationLangCode(lang string) bool {
	matched, err := regexp.MatchString(`^[a-z]{2,4}$`, lang)
	return err == nil && matched
}
