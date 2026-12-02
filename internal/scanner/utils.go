package scanner

import (
	"strings"

	"github.com/ilyxenc/rattle/internal/docker"
	"github.com/ilyxenc/rattle/internal/rules"
)

// cleanLine trims extra spaces, invisible characters, and line breaks
func cleanLine(line string) string {
	line = strings.TrimRight(line, " \t\r\n  ​") // Trailing junk
	return strings.TrimLeft(line, " \t  ​")      // Leading junk
}

// shouldIgnoreContainer determines whether a container should be excluded from
// scanning. The decision is made against a single immutable rules snapshot, so
// one evaluation never mixes old and new rules
func shouldIgnoreContainer(ci docker.ContainerInfo) bool {
	snap := rules.Current()
	if snap == nil {
		return true // No rules loaded yet — do not scan anything
	}

	return snap.ShouldIgnoreContainer(ci)
}
