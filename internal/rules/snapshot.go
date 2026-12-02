package rules

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ilyxenc/rattle/internal/docker"
	"github.com/ilyxenc/rattle/internal/logger"
	"github.com/ilyxenc/rattle/internal/models"
)

// Snapshot is an immutable, fully self-contained view of all scanning rules:
// the container filtering mode, the container filter lists and the compiled
// log patterns. Readers always observe one complete snapshot — rule lookups
// never see a half-updated (mixed old/new) state
type Snapshot struct {
	Version    uint64                         // Monotonically increasing version of the rule set
	Hash       uint64                         // Content hash, used to skip no-op reloads
	LoadedAt   time.Time                      // When the snapshot was built
	Mode       string                         // models.Whitelist / models.Blacklist
	Containers map[string]map[string][]string // mode -> rule type -> lowercased values
	LogInclude map[string][]*regexp.Regexp    // event type -> compiled include patterns
	LogExclude []*regexp.Regexp               // compiled exclude patterns (no event type)
}

// Data is the raw rule content loaded from a source (e.g. the database)
type Data struct {
	Mode       string
	Containers []models.Container
	Logs       []models.LogExclusion
}

// SourceFunc loads the raw rule data. It must return a consistent read of all
// rule tables or an error — partial data must be reported as an error so the
// previous snapshot is kept
type SourceFunc func() (Data, error)

// BuildSnapshot validates raw data and compiles it into an immutable Snapshot.
// It returns an error when the data is unusable (e.g. unknown filtering mode);
// in that case the caller must keep the previous snapshot
func BuildSnapshot(d Data) (*Snapshot, error) {
	mode := strings.ToLower(strings.TrimSpace(d.Mode))
	if mode != models.Whitelist && mode != models.Blacklist {
		return nil, fmt.Errorf("invalid container filtering mode: %q", d.Mode)
	}

	containers := map[string]map[string][]string{
		models.Blacklist: {},
		models.Whitelist: {},
	}
	for _, c := range d.Containers {
		m := strings.ToLower(strings.TrimSpace(c.Mode))
		t := strings.ToLower(strings.TrimSpace(c.Type))
		v := strings.ToLower(strings.TrimSpace(c.Value))
		if v == "" {
			continue
		}
		if _, ok := containers[m]; !ok {
			containers[m] = map[string][]string{}
		}
		containers[m][t] = append(containers[m][t], v)
	}

	include := make(map[string][]*regexp.Regexp)
	exclude := make([]*regexp.Regexp, 0, len(d.Logs))
	for _, p := range d.Logs {
		pattern := strings.TrimSpace(p.Pattern)
		if pattern == "" {
			continue
		}

		re, err := regexp.Compile(pattern)
		if err != nil {
			// A single broken pattern must not invalidate the whole rule set
			logger.Log.Warnf("Invalid regex pattern skipped: %q: %v", pattern, err)
			continue
		}

		if p.MatchType == models.MatchTypeExclude {
			exclude = append(exclude, re)
		} else {
			eventType := strings.ToLower(strings.TrimSpace(p.EventType))
			include[eventType] = append(include[eventType], re)
		}
	}

	return &Snapshot{
		Hash:       hashData(d),
		LoadedAt:   time.Now(),
		Mode:       mode,
		Containers: containers,
		LogInclude: include,
		LogExclude: exclude,
	}, nil
}

// hashData computes a stable content hash so unchanged reloads are no-ops
func hashData(d Data) uint64 {
	h := fnv.New64a()

	h.Write([]byte(strings.ToLower(strings.TrimSpace(d.Mode))))

	containers := make([]string, 0, len(d.Containers))
	for _, c := range d.Containers {
		containers = append(containers, strings.ToLower(c.Mode)+"\x00"+strings.ToLower(c.Type)+"\x00"+strings.ToLower(c.Value))
	}
	sort.Strings(containers)
	for _, c := range containers {
		h.Write([]byte(c))
		h.Write([]byte{0})
	}

	logs := make([]string, 0, len(d.Logs))
	for _, p := range d.Logs {
		logs = append(logs, p.MatchType+"\x00"+p.EventType+"\x00"+p.Pattern)
	}
	sort.Strings(logs)
	for _, l := range logs {
		h.Write([]byte(l))
		h.Write([]byte{0})
	}

	return h.Sum64()
}

// ShouldIgnoreContainer determines whether a container should be excluded from
// scanning, based on the filtering mode (whitelist or blacklist) and the
// matching rules held by this snapshot
//
// Matching logic:
//   - In "whitelist" mode: the container is ignored unless it matches at least
//     one entry from the include list (ID prefix, label, name or image)
//   - In "blacklist" mode: the container is ignored if it matches any entry
//     from the exclude list (ID prefix, label, name or image)
func (s *Snapshot) ShouldIgnoreContainer(ci docker.ContainerInfo) bool {
	name := strings.ToLower(ci.Name)
	image := strings.ToLower(ci.Image)
	id := strings.ToLower(ci.ID)
	labels := make([]string, 0, len(ci.Labels))
	for key, val := range ci.Labels {
		labels = append(labels, strings.ToLower(key+"="+val))
	}

	// Whitelist mode: must match at least one
	if s.Mode == models.Whitelist {
		if matchesAny(id, s.Containers[models.Whitelist][models.ContainerID], strings.HasPrefix) {
			return false
		}
		if anyLabelMatches(labels, s.Containers[models.Whitelist][models.ContainerLabel]) {
			return false
		}
		if matchesAny(name, s.Containers[models.Whitelist][models.ContainerName], strings.Contains) {
			return false
		}
		if matchesAny(image, s.Containers[models.Whitelist][models.ContainerImage], strings.Contains) {
			return false
		}
		return true // Not in whitelist → ignore
	}

	// Blacklist mode: must NOT match any
	if matchesAny(id, s.Containers[models.Blacklist][models.ContainerID], strings.HasPrefix) {
		return true
	}
	if anyLabelMatches(labels, s.Containers[models.Blacklist][models.ContainerLabel]) {
		return true
	}
	if matchesAny(name, s.Containers[models.Blacklist][models.ContainerName], strings.Contains) {
		return true
	}
	if matchesAny(image, s.Containers[models.Blacklist][models.ContainerImage], strings.Contains) {
		return true
	}
	return false // Not in blacklist → allow
}

// DetectEventType returns the matching event type for the given log line, or
// an empty string if it matches nothing or is excluded
func (s *Snapshot) DetectEventType(line string) string {
	if line == "" {
		return ""
	}

	// First check if line is excluded
	for _, re := range s.LogExclude {
		if re.MatchString(line) {
			return ""
		}
	}

	// Now check which event type matches (deterministic order)
	eventTypes := make([]string, 0, len(s.LogInclude))
	for et := range s.LogInclude {
		eventTypes = append(eventTypes, et)
	}
	sort.Strings(eventTypes)

	for _, eventType := range eventTypes {
		for _, re := range s.LogInclude[eventType] {
			if re.MatchString(line) {
				return eventType
			}
		}
	}

	return ""
}

// IsLogError reports whether the given log line matches the "error" event type
func (s *Snapshot) IsLogError(line string) bool {
	return s.DetectEventType(strings.TrimSpace(line)) == models.EventTypeError
}

// matchesAny checks if the value matches any pattern using the given matcher function
func matchesAny(value string, patterns []string, matchFn func(string, string) bool) bool {
	for _, p := range patterns {
		if matchFn(value, p) {
			return true
		}
	}
	return false
}

// anyLabelMatches checks if labels values matches any pattern
func anyLabelMatches(actualLabels []string, filters []string) bool {
	for _, actual := range actualLabels {
		if matchesAny(actual, filters, strings.Contains) {
			return true
		}
	}
	return false
}
