// SPDX-License-Identifier: GPL-3.0-or-later

package snapshot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// contractsArchiveDir is the directory in the zip archive of all contracts.
const contractsArchiveDir = "scribe_data_contracts"

// contractExtensions are the file extensions of contracts in order of preference.
var contractExtensions = []string{".yaml", ".yml"}

// contractFile is a data contract that has been converted to JSON.
type contractFile struct {
	lang string
	json []byte
}

// MARK: YAML to JSON

// contractToJSON converts a YAML data contract into indented JSON.
// Keys keep their order from the YAML file, as numbered keys (1, 2, ...) set the order that values are shown in.
func contractToJSON(data []byte) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, err
	}

	var compact bytes.Buffer
	if err := writeJSONNode(&compact, &document); err != nil {
		return nil, err
	}

	var indented bytes.Buffer
	err := json.Indent(&indented, compact.Bytes(), "", "  ")
	return indented.Bytes(), err
}

// writeJSONNode writes a YAML node to the buffer as JSON.
func writeJSONNode(buf *bytes.Buffer, node *yaml.Node) error {
	switch node.Kind {
	case yaml.DocumentNode:
		return writeJSONNode(buf, node.Content[0])

	case yaml.MappingNode:
		buf.WriteByte('{')
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			if key.Kind != yaml.ScalarNode {
				return fmt.Errorf("unsupported key that isn't a string on line %d", key.Line)
			}

			if i > 0 {
				buf.WriteByte(',')
			}
			writeJSONString(buf, key.Value)
			buf.WriteByte(':')
			if err := writeJSONNode(buf, value); err != nil {
				return err
			}
		}
		buf.WriteByte('}')

	case yaml.SequenceNode:
		buf.WriteByte('[')
		for i, item := range node.Content {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeJSONNode(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')

	case yaml.AliasNode:
		return writeJSONNode(buf, node.Alias)

	case yaml.ScalarNode:
		return writeJSONScalar(buf, node)

	default:
		// Note: An empty YAML file has no nodes.
		buf.WriteString("null")
	}

	return nil
}

// writeJSONScalar writes a YAML scalar to the buffer as a JSON null, boolean, number or string.
func writeJSONScalar(buf *bytes.Buffer, node *yaml.Node) error {
	var value any
	switch node.ShortTag() {
	case "!!null":
		value = nil

	case "!!bool", "!!int", "!!float":
		if err := node.Decode(&value); err != nil {
			return err
		}

	default:
		// Note: Strings and other scalars such as dates are kept as they're written in the YAML file.
		writeJSONString(buf, node.Value)
		return nil
	}

	return writeJSONValue(buf, value)
}

// writeJSONValue writes a value to the buffer as JSON without escaping HTML characters.
func writeJSONValue(buf *bytes.Buffer, value any) error {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return err
	}

	buf.Write(bytes.TrimSuffix(out.Bytes(), []byte("\n")))
	return nil
}

// writeJSONString writes a string to the buffer as JSON without escaping HTML characters.
func writeJSONString(buf *bytes.Buffer, value string) {
	// Note: Encoding a string as JSON can't fail.
	_ = writeJSONValue(buf, value)
}

// MARK: Contract Loading

// readContract reads a contract file and converts it to JSON.
func readContract(filePath, lang string) (contractFile, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return contractFile{}, fmt.Errorf("could not read contract file for %s: %w", lang, err)
	}

	contractJSON, err := contractToJSON(data)
	if err != nil {
		return contractFile{}, fmt.Errorf("could not convert contract for %s: %w", lang, err)
	}

	return contractFile{lang: lang, json: contractJSON}, nil
}

// LoadContract loads the contract for a language as JSON.
// It returns an error wrapping fs.ErrNotExist if there's no contract for the language.
func LoadContract(contractsDir, lang string) (Contract, error) {
	for _, ext := range contractExtensions {
		filePath := filepath.Join(contractsDir, lang+ext)
		if _, err := os.Stat(filePath); err == nil {
			contract, err := readContract(filePath, lang)
			if err != nil {
				return Contract{}, err
			}
			return Contract{lang: contract.lang, json: contract.json}, nil
		}
	}

	return Contract{}, fmt.Errorf("no contract file found for %s: %w", lang, fs.ErrNotExist)
}

// LoadAllContracts loads all contracts in a directory as JSON, sorted by language.
// Contracts that can't be read or converted are skipped.
// It returns an error wrapping fs.ErrNotExist if the directory is missing or has no contracts.
func LoadAllContracts(contractsDir string) ([]Contract, error) {
	contracts, err := loadAllContracts(contractsDir)
	if err != nil {
		return nil, err
	}

	result := make([]Contract, 0, len(contracts))
	for _, contract := range contracts {
		result = append(result, Contract{lang: contract.lang, json: contract.json})
	}

	return result, nil
}

// loadAllContracts loads all contracts in a directory as JSON, sorted by language.
// Contracts that can't be read or converted are skipped.
// It returns an error wrapping fs.ErrNotExist if the directory is missing or has no contracts.
func loadAllContracts(contractsDir string) ([]contractFile, error) {
	files, err := os.ReadDir(contractsDir)
	if err != nil {
		return nil, fmt.Errorf("could not read contracts directory: %w", err)
	}

	contracts := []contractFile{}
	loaded := make(map[string]bool)

	// Note: Files are sorted by name, so .yaml contracts are loaded before .yml ones for the same language.
	for _, file := range files {
		ext := filepath.Ext(file.Name())
		lang := strings.TrimSuffix(file.Name(), ext)
		if file.IsDir() || (ext != ".yaml" && ext != ".yml") || loaded[lang] {
			continue
		}

		filePath := filepath.Join(contractsDir, file.Name())
		contract, err := readContract(filePath, lang)
		if err != nil {
			continue
		}

		contracts = append(contracts, contract)
		loaded[lang] = true
	}

	if len(contracts) == 0 {
		return nil, fmt.Errorf("no contract files found in %s: %w", contractsDir, fs.ErrNotExist)
	}

	return contracts, nil
}
