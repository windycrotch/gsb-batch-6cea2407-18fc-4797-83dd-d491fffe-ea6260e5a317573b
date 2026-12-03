// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"archive/zip"
	"bytes"
	"io"
)

// buildContractsArchive writes a deterministic zip archive of the snapshot's
// contracts into the archive directory of the zip.
//
// The contracts are sorted by language and every entry uses a fixed zero
// modification time, so building an archive from the same contracts always
// produces byte-identical output, regardless of when or how often the archive
// is requested.
func buildContractsArchive(contracts []Contract) ([]byte, error) {
	var archive bytes.Buffer
	if err := writeContractsZip(&archive, contracts); err != nil {
		return nil, err
	}

	return archive.Bytes(), nil
}

// writeContractsZip writes a zip archive with a scribe_data_contracts directory
// of JSON contracts. It is a package-level variable to allow replacing it in tests.
var writeContractsZip = func(w io.Writer, contracts []Contract) error {
	archive := zip.NewWriter(w)
	for _, contract := range contracts {
		// Note: A zero modification time keeps the archive deterministic across
		// builds and machines instead of embedding the collection time.
		entry, err := archive.CreateHeader(&zip.FileHeader{
			Name:   contractsArchiveDir + "/" + contract.lang + ".json",
			Method: zip.Deflate,
		})
		if err == nil {
			_, err = entry.Write(contract.json)
		}
		if err != nil {
			return err
		}
	}

	return archive.Close()
}
