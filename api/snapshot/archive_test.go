// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingWriter is a writer that always fails.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestBuildContractsArchive_Deterministic(t *testing.T) {
	contracts := []Contract{
		{lang: "de", json: []byte(`{"prepositions": {}}`)},
		{lang: "en", json: []byte(`{"nouns": {}}`)},
	}

	first, err := buildContractsArchive(contracts)
	require.NoError(t, err)
	second, err := buildContractsArchive(contracts)
	require.NoError(t, err)

	// Repeated builds from the same contents are byte-identical.
	assert.Equal(t, first, second)

	reader, err := zip.NewReader(bytes.NewReader(first), int64(len(first)))
	require.NoError(t, err)
	require.Len(t, reader.File, 2)

	// Entries are ordered and named stably.
	assert.Equal(t, "scribe_data_contracts/de.json", reader.File[0].Name)
	assert.Equal(t, "scribe_data_contracts/en.json", reader.File[1].Name)

	// The modification time is the fixed zero DOS epoch so the archive doesn't
	// depend on the collection clock (Go reads it back as 1979-11-30 UTC).
	zeroDOSEpoch := time.Date(1979, time.November, 30, 0, 0, 0, 0, time.UTC)
	assert.True(t, reader.File[0].Modified.Equal(zeroDOSEpoch))
	assert.True(t, reader.File[1].Modified.Equal(zeroDOSEpoch))

	for i, file := range reader.File {
		content, err := file.Open()
		require.NoError(t, err)
		data, err := io.ReadAll(content)
		require.NoError(t, err)
		assert.Equal(t, contracts[i].json, data)
	}
}

func TestBuildContractsArchive_OrderIndependent(t *testing.T) {
	contents := []Contract{
		{lang: "de", json: []byte(`{"prepositions": {}}`)},
		{lang: "en", json: []byte(`{"nouns": {}}`)},
	}

	// The snapshot sorts contracts before archiving, so explicitly build the
	// ordered form and compare with a reversed input that is re-sorted.
	ordered, err := buildContractsArchive(contents)
	require.NoError(t, err)

	reversed := []Contract{contents[1], contents[0]}
	sorted := append([]Contract(nil), reversed...)
	// Mimic the sorting performed when a snapshot is built.
	for i := 0; i < len(sorted); i++ {
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j].lang < sorted[i].lang {
				sorted[i], sorted[j] = sorted[j], sorted[i]
			}
		}
	}
	rebuilt, err := buildContractsArchive(sorted)
	require.NoError(t, err)
	assert.Equal(t, ordered, rebuilt)
}

func TestWriteContractsZip_PropagatesErrors(t *testing.T) {
	assert.Error(t, writeContractsZip(failingWriter{}, []Contract{{lang: "en", json: []byte("{}")}}))
}

// TestBuild_ArchiveFailureFailsBuild verifies an archive writer failure makes
// the whole build fail rather than publishing a snapshot without an archive.
func TestBuild_ArchiveFailureFailsBuild(t *testing.T) {
	original := writeContractsZip
	writeContractsZip = func(io.Writer, []Contract) error { return errors.New("zip failed") }
	t.Cleanup(func() { writeContractsZip = original })

	sources := workingSources(t)
	snap, err := Build(1, sources)
	require.Error(t, err)
	assert.Nil(t, snap)
	assert.Contains(t, err.Error(), "zip failed")
}

// TestSnapshotArchiveMatchesZipWriter ensures the snapshot archive is produced
// through the same writer used to serve the contracts.
func TestSnapshotArchiveMatchesZipWriter(t *testing.T) {
	sources := workingSources(t)
	snap, err := Build(7, sources)
	require.NoError(t, err)

	var buffer bytes.Buffer
	require.NoError(t, writeContractsZip(&buffer, snap.Contracts()))
	assert.Equal(t, buffer.Bytes(), snap.Archive())
}
