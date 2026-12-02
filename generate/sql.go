package generate

import (
	"fmt"
	"sort"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/zclconf/go-cty/cty"
)

type Column struct {
	Name  string
	Type  string
	Final bool // utility flag for setting types, finalized when type is known
}

// GenerateCreateDDL creates a CREATE statement for the table with `name` if it
// does not exist yet. Column order follows Go map iteration; callers that need
// a stable, schema-defined order should use GenerateCreateDDLOrdered.
//
// The statement is non-destructive: retries, reconnects and process restarts
// must never drop already-written rows.
func GenerateCreateDDL(tableName string, cols map[string]cty.Value) (string, error) {
	columns, err := GenerateColumns(cols)
	if err != nil {
		return "", err
	}

	ddl := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (\n\tid SERIAL PRIMARY KEY,", QuoteIdent(tableName))

	for _, col := range columns {
		ddl += fmt.Sprintf("\n\t%s %s,", QuoteIdent(col.Name), col.Type)
	}

	ddl = strings.TrimSuffix(ddl, ",")
	ddl += "\n);"

	return ddl, nil
}

// GenerateCreateDDLOrdered is like GenerateCreateDDL but emits the columns in
// the given stable `order` (typically the save-block attribute order). Any
// column present in cols but missing from order is appended after the ordered
// ones in sorted order so no column is ever lost.
func GenerateCreateDDLOrdered(tableName string, cols map[string]cty.Value, order []string) (string, error) {
	orderedCols, err := GenerateColumnsOrdered(cols, order)
	if err != nil {
		return "", err
	}

	ddl := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (\n\tid SERIAL PRIMARY KEY,", QuoteIdent(tableName))
	for _, col := range orderedCols {
		ddl += fmt.Sprintf("\n\t%s %s,", QuoteIdent(col.Name), col.Type)
	}

	ddl = strings.TrimSuffix(ddl, ",")
	ddl += "\n);"

	return ddl, nil
}

// QuoteIdent quotes a SQL identifier (table or column name) with double quotes,
// escaping embedded quotes. Names come from the HCL save block; quoting
// keeps arbitrary attribute names safe.
func QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// GenerateInsertSQL generates INSERT statements based on the tableName and the
// toInsert values.
func GenerateInsertSQL(tableName string, toInsert map[string]string) string {
	columns := "("
	values := "("

	for col, val := range toInsert {
		columns += QuoteIdent(col) + ","
		values += fmt.Sprintf("'%s',", strings.ReplaceAll(val, "'", "''"))
	}

	columns = strings.TrimSuffix(columns, ",") + ")"
	values = strings.TrimSuffix(values, ",") + ")"

	return fmt.Sprintf("INSERT INTO %s %s VALUES %s;", QuoteIdent(tableName), columns, values)
}

// BuildParameterizedInsert builds a parameterized INSERT statement for the
// given ordered columns and returns the placeholder list (1..n). The caller
// passes the values as arguments to the database driver.
func BuildParameterizedInsert(tableName string, columns []string) string {
	quotedCols := make([]string, len(columns))
	placeholders := make([]string, len(columns))
	for i, col := range columns {
		quotedCols[i] = QuoteIdent(col)
		placeholders[i] = fmt.Sprintf("$%d", i+1)
	}

	return fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)",
		QuoteIdent(tableName), strings.Join(quotedCols, ", "), strings.Join(placeholders, ", "))
}

// AddColumnTypesFromABI cross-references the name ("event" or "method") with the ABI,
// to fill in which types the columns need to be. These types get converted to SQL types
// eventually.
func AddColumnTypesFromABI(name string, abi abi.ABI, columns []*Column) []*Column {
	for _, col := range columns {
		// METHODS
		method := abi.Methods[name]
		for _, i := range method.Inputs {
			if i.Name == col.Name {
				col.Type = ABIToSQLType(ABIType(i.Type.String()))
				col.Final = true
			}
		}

		for _, o := range method.Outputs {
			if o.Name == col.Name {
				col.Type = ABIToSQLType(ABIType(o.Type.String()))
				col.Final = true
			}
		}

		// Some ABI outputs have no name (when it's the only return value)
		// so this is what we check here. Any col that's not finalized is
		// the one that we need to link to the ABI return value
		if len(method.Outputs) == 1 && !col.Final {
			col.Type = ABIToSQLType(ABIType(method.Outputs[0].Type.String()))
			col.Final = true
		}

		// EVENTS
		event := abi.Events[name]
		for _, o := range event.Inputs {
			if o.Name == col.Name {
				col.Type = ABIToSQLType(ABIType(o.Type.String()))
				col.Final = true
			}
		}
	}

	return columns
}

func GenerateColumns(cols map[string]cty.Value) ([]Column, error) {
	columns := make([]Column, len(cols))

	i := 0
	for k, v := range cols {
		columns[i] = Column{
			Name:  k,
			Type:  CtyToSQLType(v.Type()),
			Final: true,
		}
		i++
	}

	return columns, nil
}

// GenerateColumnsOrdered returns columns in the requested stable order.
// Columns not listed in order are appended in sorted name order, which keeps
// the result deterministic even if the save map contains an unexpected key.
func GenerateColumnsOrdered(cols map[string]cty.Value, order []string) ([]Column, error) {
	byName := make(map[string]Column, len(cols))
	for k, v := range cols {
		byName[k] = Column{Name: k, Type: CtyToSQLType(v.Type()), Final: true}
	}

	columns := make([]Column, 0, len(cols))
	seen := make(map[string]bool, len(cols))

	for _, name := range order {
		if col, ok := byName[name]; ok && !seen[name] {
			columns = append(columns, col)
			seen[name] = true
		}
	}

	remaining := make([]string, 0)
	for name := range byName {
		if !seen[name] {
			remaining = append(remaining, name)
		}
	}
	sort.Strings(remaining)
	for _, name := range remaining {
		columns = append(columns, byName[name])
	}

	return columns, nil
}
