// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testNow is a fixed collection time used in tests.
var testNow = time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)

// writeSnapshotContractFiles creates a contracts directory with the given files.
func writeSnapshotContractFiles(t *testing.T, files map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}

	return dir
}

// workingSources returns deterministic sources that build successfully.
func workingSources(t *testing.T) Sources {
	t.Helper()

	return Sources{
		GetAvailableLanguages: func() ([]string, error) { return []string{"de", "en"}, nil },
		GetLanguageDataTypes: func(lang string) ([]string, error) {
			switch lang {
			case "en":
				return []string{"nouns", "verbs"}, nil
			case "de":
				return []string{"nouns"}, nil
			default:
				return nil, nil
			}
		},
		GetLanguageVersions: func(_ string) (map[string]string, error) {
			return map[string]string{"nouns_last_modified": "2026-10-20"}, nil
		},
		ContractsDir: writeSnapshotContractFiles(t, map[string]string{
			"en.yaml": "nouns:\n  genders:\n    canonical: [gender]\n",
			"de.yaml": "prepositions:\n  case: grammaticalCase\n",
		}),
		Now: func() time.Time { return testNow },
	}
}

// MARK: Build

func TestBuild_Success(t *testing.T) {
	sources := workingSources(t)

	snap, err := Build(1, sources)
	require.NoError(t, err)
	require.NotNil(t, snap)

	assert.Equal(t, uint64(1), snap.ID())
	assert.Equal(t, testNow, snap.CreatedAt())

	// Languages are sorted by code.
	require.Len(t, snap.Languages(), 2)
	assert.Equal(t, "de", snap.Languages()[0].Code())
	assert.Equal(t, []string{"nouns"}, snap.Languages()[0].DataTypes())
	assert.Equal(t, "en", snap.Languages()[1].Code())
	assert.Equal(t, []string{"nouns", "verbs"}, snap.Languages()[1].DataTypes())
	assert.Equal(t, map[string]string{"nouns_last_modified": "2026-10-20"}, snap.Languages()[1].Versions())

	// Contracts are sorted by code and converted to JSON.
	require.Len(t, snap.Contracts(), 2)
	assert.Equal(t, "de", snap.Contracts()[0].Lang())
	assert.Equal(t, "en", snap.Contracts()[1].Lang())
	assert.JSONEq(t, `{"nouns": {"genders": {"canonical": ["gender"]}}}`, string(snap.Contracts()[1].JSON()))

	// The archive is materialized in the snapshot.
	assert.NotEmpty(t, snap.Archive())

	language, ok := snap.Language("en")
	require.True(t, ok)
	assert.Equal(t, "en", language.Code())
	_, ok = snap.Language("fr")
	assert.False(t, ok)

	contract, ok := snap.ContractFor("de")
	require.True(t, ok)
	assert.Equal(t, "de", contract.Lang())
	_, ok = snap.ContractFor("fr")
	assert.False(t, ok)
}

func TestBuild_AllOrNothingFailures(t *testing.T) {
	t.Run("fails when available languages can't be collected", func(t *testing.T) {
		sources := workingSources(t)
		sources.GetAvailableLanguages = func() ([]string, error) { return nil, errors.New("database unavailable") }

		snap, err := Build(1, sources)
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.Contains(t, err.Error(), "could not collect available languages")
	})

	t.Run("fails when data types for a language can't be collected", func(t *testing.T) {
		sources := workingSources(t)
		sources.GetLanguageDataTypes = func(string) ([]string, error) {
			return nil, errors.New("data types query failed")
		}

		snap, err := Build(1, sources)
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.Contains(t, err.Error(), "could not collect data types")
	})

	t.Run("fails when versions for a language can't be collected", func(t *testing.T) {
		sources := workingSources(t)
		sources.GetLanguageVersions = func(string) (map[string]string, error) {
			return nil, errors.New("versions query failed")
		}

		snap, err := Build(1, sources)
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.Contains(t, err.Error(), "could not collect versions")
	})

	t.Run("fails when the contracts directory is missing", func(t *testing.T) {
		sources := workingSources(t)
		sources.ContractsDir = filepath.Join(t.TempDir(), "missing")

		snap, err := Build(1, sources)
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("fails when the contracts directory has no contracts", func(t *testing.T) {
		sources := workingSources(t)
		sources.ContractsDir = t.TempDir()

		snap, err := Build(1, sources)
		require.Error(t, err)
		assert.Nil(t, snap)
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("fails with incomplete sources", func(t *testing.T) {
		_, err := Build(1, Sources{})
		require.Error(t, err)
	})
}

// MARK: Contracts

func TestLoadContract(t *testing.T) {
	t.Run("loads a yaml contract as JSON", func(t *testing.T) {
		dir := writeSnapshotContractFiles(t, map[string]string{"en.yaml": "nouns:\n  genders:\n    canonical: [gender]\n"})

		contract, err := LoadContract(dir, "en")
		require.NoError(t, err)
		assert.Equal(t, "en", contract.Lang())
		assert.JSONEq(t, `{"nouns": {"genders": {"canonical": ["gender"]}}}`, string(contract.JSON()))
	})

	t.Run("falls back to a yml contract", func(t *testing.T) {
		dir := writeSnapshotContractFiles(t, map[string]string{"de.yml": "prepositions:\n  case: grammaticalCase\n"})

		contract, err := LoadContract(dir, "de")
		require.NoError(t, err)
		assert.JSONEq(t, `{"prepositions": {"case": "grammaticalCase"}}`, string(contract.JSON()))
	})

	t.Run("missing contract", func(t *testing.T) {
		_, err := LoadContract(t.TempDir(), "en")
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})
}

func TestLoadAllContracts(t *testing.T) {
	t.Run("loads yaml and yml contracts sorted by language", func(t *testing.T) {
		dir := writeSnapshotContractFiles(t, map[string]string{
			"en.yaml":   "nouns: {}\n",
			"de.yml":    "prepositions: {}\n",
			"README.md": "# Contracts\n",
		})

		contracts, err := LoadAllContracts(dir)
		require.NoError(t, err)
		require.Len(t, contracts, 2)
		assert.Equal(t, "de", contracts[0].Lang())
		assert.Equal(t, "en", contracts[1].Lang())
	})

	t.Run("prefers a yaml contract over a yml contract", func(t *testing.T) {
		dir := writeSnapshotContractFiles(t, map[string]string{
			"en.yaml": "nouns: {}\n",
			"en.yml":  "prepositions: {}\n",
		})

		contracts, err := LoadAllContracts(dir)
		require.NoError(t, err)
		require.Len(t, contracts, 1)
		assert.Contains(t, string(contracts[0].JSON()), "nouns")
	})

	t.Run("skips directories and contracts that can't be converted", func(t *testing.T) {
		dir := writeSnapshotContractFiles(t, map[string]string{
			"en.yaml": "nouns: {}\n",
			"fr.yaml": "nouns: [unclosed\n",
		})
		require.NoError(t, os.Mkdir(filepath.Join(dir, "nested.yaml"), 0o700))

		contracts, err := LoadAllContracts(dir)
		require.NoError(t, err)
		require.Len(t, contracts, 1)
		assert.Equal(t, "en", contracts[0].Lang())
	})

	t.Run("missing directory", func(t *testing.T) {
		_, err := LoadAllContracts(filepath.Join(t.TempDir(), "missing"))
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("directory without contracts", func(t *testing.T) {
		_, err := LoadAllContracts(writeSnapshotContractFiles(t, map[string]string{"README.md": "# Contracts\n"}))
		assert.ErrorIs(t, err, fs.ErrNotExist)
	})
}

// MARK: YAML conversion

func TestContractToJSON(t *testing.T) {
	t.Run("keeps the order of numbered keys", func(t *testing.T) {
		var contract strings.Builder
		contract.WriteString("verbs:\n  conjugations:\n")
		for i := 1; i <= 11; i++ {
			fmt.Fprintf(&contract, "    %d:\n      sectionTitle: Section %d\n", i, i)
		}

		out, err := contractToJSON([]byte(contract.String()))
		require.NoError(t, err)

		// Keys should appear in file order, not lexicographically (so 2 comes before 10).
		pos := func(key string) int { return bytes.Index(out, []byte(key)) }
		assert.Less(t, pos(`"Section 2"`), pos(`"Section 10"`))
		assert.Less(t, pos(`"Section 10"`), pos(`"Section 11"`))
	})

	t.Run("converts values to their JSON types", func(t *testing.T) {
		out, err := contractToJSON([]byte("number: 1\nbool: true\nnull_value: null\nlist: [a, b]\n"))
		require.NoError(t, err)
		assert.JSONEq(t, `{"number": 1, "bool": true, "null_value": null, "list": ["a", "b"]}`, string(out))
	})

	t.Run("errors on invalid YAML", func(t *testing.T) {
		_, err := contractToJSON([]byte("nouns: [unclosed\n"))
		assert.Error(t, err)
	})

	t.Run("resolves aliases", func(t *testing.T) {
		out, err := contractToJSON([]byte("base: &base [gender]\ncopy: *base\n"))
		require.NoError(t, err)
		assert.JSONEq(t, `{"base": ["gender"], "copy": ["gender"]}`, string(out))
	})

	t.Run("converts an empty document to null", func(t *testing.T) {
		out, err := contractToJSON(nil)
		require.NoError(t, err)
		assert.Equal(t, "null", string(out))
	})
}
