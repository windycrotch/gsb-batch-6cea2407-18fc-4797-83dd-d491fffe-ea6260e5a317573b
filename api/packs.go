// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"regexp"
	"strings"
)

// languagePackFileRegex matches language data packs such as ENLanguageData.sqlite.
var languagePackFileRegex = regexp.MustCompile(`^([A-Za-z]{2})LanguageData\.sqlite$`)

// packLanguageCode returns the canonical lowercase language code of a SQLite
// pack file name, or an empty string when the name does not match the
// <LL>LanguageData.sqlite convention.
func packLanguageCode(fileName string) string {
	matches := languagePackFileRegex.FindStringSubmatch(fileName)
	if len(matches) != 2 {
		return ""
	}
	return strings.ToLower(matches[1])
}
