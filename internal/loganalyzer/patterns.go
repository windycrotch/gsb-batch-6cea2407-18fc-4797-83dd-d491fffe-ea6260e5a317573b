package loganalyzer

import (
	"strings"

	"github.com/ilyxenc/rattle/internal/models"
	"github.com/ilyxenc/rattle/internal/rules"
)

// IsLogError returns true if the provided log line matches any known error pattern
func IsLogError(line string) bool {
	return DetectEventType(strings.TrimSpace(line)) == models.EventTypeError
}

// DetectEventType returns the matching event type for the given line, or empty string if it matches nothing or is excluded.
// The decision is made against a single immutable rules snapshot
func DetectEventType(line string) string {
	snap := rules.Current()
	if snap == nil {
		return "" // No rules loaded yet — treat nothing as a match
	}

	return snap.DetectEventType(line)
}
