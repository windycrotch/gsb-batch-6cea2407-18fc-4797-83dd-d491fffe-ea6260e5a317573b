// Package secrets is the server-side secret store of a central server: one
// JSON file per tenant under {dataDir}/env/{tenant}.json holding name→value
// pairs. Tenant configs keep "${NAME}" references; the values are resolved
// from here on load, so they never appear in configs, deploy payloads or
// logs.
package secrets

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"

	"github.com/attisvalentin/supacraft/internal/envref"
)

// ErrNotUTF8 rejects secret values that are not valid UTF-8.
var ErrNotUTF8 = errors.New("secret value must be valid UTF-8")

// MaxValueBytes is the largest accepted secret value.
const MaxValueBytes = 64 * 1024

// validTenantID matches the ids the CLI generates; anything else — "../x" —
// must not reach the filesystem.
var validTenantID = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// mu serializes read-modify-write cycles across Store instances (callers
// create a Store per operation).
var mu sync.Mutex

// Store reads and writes the env directory of one data directory.
type Store struct {
	dir string
}

// New returns the store rooted at {dataDir}/env.
func New(dataDir string) *Store {
	return &Store{dir: filepath.Join(dataDir, "env")}
}

func (s *Store) file(tenantID string) (string, error) {
	if !validTenantID.MatchString(tenantID) {
		return "", fmt.Errorf("invalid tenant id %q", tenantID)
	}
	return filepath.Join(s.dir, tenantID+".json"), nil
}

// Values returns the tenant's name→value pairs; an empty map when the tenant
// has none.
func (s *Store) Values(tenantID string) (map[string]string, error) {
	file, err := s.file(tenantID)
	if err != nil {
		return nil, err
	}
	mu.Lock()
	defer mu.Unlock()
	return readValues(file)
}

func readValues(file string) (map[string]string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	vals := map[string]string{}
	if err := json.Unmarshal(data, &vals); err != nil {
		return nil, fmt.Errorf("parse %s: %w", file, err)
	}
	return vals, nil
}

// Names returns the tenant's secret names, sorted.
func (s *Store) Names(tenantID string) ([]string, error) {
	vals, err := s.Values(tenantID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(vals))
	for name := range vals {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// Set stores name=value for the tenant.
func (s *Store) Set(tenantID, name, value string) error {
	if !envref.NameRe.MatchString(name) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	file, err := s.file(tenantID)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	vals, err := readValues(file)
	if err != nil {
		return err
	}
	vals[name] = value
	return writeValues(file, vals)
}

// Unset drops one secret of the tenant; a missing name is not an error.
func (s *Store) Unset(tenantID, name string) error {
	file, err := s.file(tenantID)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	vals, err := readValues(file)
	if err != nil {
		return err
	}
	if _, ok := vals[name]; !ok {
		return nil
	}
	delete(vals, name)
	if len(vals) == 0 {
		err := os.Remove(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeValues(file, vals)
}

// Remove deletes all of the tenant's secrets; a missing file is not an error.
func (s *Store) Remove(tenantID string) error {
	file, err := s.file(tenantID)
	if err != nil {
		return err
	}
	mu.Lock()
	defer mu.Unlock()
	err = os.Remove(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// writeValues writes the file atomically: a temp file renamed over the old
// one, so a crash mid-write can't leave a truncated store.
func writeValues(file string, vals map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(vals, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}
