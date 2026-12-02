package db

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/chainbound/apollo/generate"
	"github.com/chainbound/apollo/log"
	_ "github.com/lib/pq"
	"github.com/zclconf/go-cty/cty"
)

// TestKeyedInsertIdempotentPostgres verifies the durable exactly-once DB path
// against a real Postgres. It is skipped unless APOLLO_TEST_PG_DSN is set, e.g.
//
//	APOLLO_TEST_PG_DSN='postgres://chainreader:chainreader@127.0.0.1:55432/postgres?sslmode=disable'
func TestKeyedInsertIdempotentPostgres(t *testing.T) {
	dsn := os.Getenv("APOLLO_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set APOLLO_TEST_PG_DSN to run the Postgres idempotency integration test")
	}

	pdb, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pdb.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if err := pdb.PingContext(ctx); err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := pdb.PingContext(ctx); err != nil {
		t.Fatalf("postgres not ready: %v", err)
	}

	d := &DB{
		connStr: dsn,
		pdb:     pdb,
		logger:  log.NewLogger("db-e2e"),
		Settings: DbSettings{
			DefaultTimeout: 20 * time.Second,
		},
	}

	table := fmt.Sprintf("apollo_e2e_keyed_%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = pdb.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS %s", generate.QuoteIdent(table)))
		_, _ = pdb.ExecContext(context.Background(), "DELETE FROM "+generate.QuoteIdent(DedupTable)+" WHERE query_name = $1", table)
	})

	cols := map[string]cty.Value{
		"block":   cty.NumberIntVal(42),
		"tx_hash": cty.StringVal("0xabc"),
		"amount":  cty.NumberFloatVal(123.5),
	}
	order := []string{"block", "tx_hash", "amount"}

	if err := d.CreateTableOrdered(ctx, table, cols, order); err != nil {
		t.Fatalf("CreateTableOrdered: %v", err)
	}

	row := map[string]string{"block": "42", "tx_hash": "0xabc", "amount": "123.5"}

	dup, err := d.InsertResultKeyed(ctx, table, row, order, "log-key-1")
	if err != nil {
		t.Fatalf("first keyed insert: %v", err)
	}
	if dup {
		t.Fatal("first insert must not be reported duplicate")
	}

	// Replay the same source key (shard retry / switch overlap): must be a
	// no-op at the data table level.
	replay := map[string]string{"block": "42", "tx_hash": "0xabc", "amount": "999"}
	dup, err = d.InsertResultKeyed(ctx, table, replay, order, "log-key-1")
	if err != nil {
		t.Fatalf("replay keyed insert: %v", err)
	}
	if !dup {
		t.Fatal("replayed key must be reported duplicate")
	}

	// A different source key inserts a second row.
	row2 := map[string]string{"block": "43", "tx_hash": "0xdef", "amount": "7"}
	if _, err := d.InsertResultKeyed(ctx, table, row2, order, "log-key-2"); err != nil {
		t.Fatalf("second keyed insert: %v", err)
	}

	var count int
	if err := pdb.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %s", generate.QuoteIdent(table))).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("data table has %d rows, want exactly 2 (replay must not duplicate)", count)
	}

	// Column order must match the registered order in the catalog.
	rows, err := pdb.QueryContext(ctx, `SELECT column_name FROM information_schema.columns
		WHERE table_name = $1 AND column_name <> 'id' ORDER BY ordinal_position`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var gotCols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		gotCols = append(gotCols, c)
	}
	wantCols := []string{"block", "tx_hash", "amount"}
	if len(gotCols) != len(wantCols) {
		t.Fatalf("columns = %v, want %v", gotCols, wantCols)
	}
	for i := range wantCols {
		if gotCols[i] != wantCols[i] {
			t.Fatalf("column order = %v, want %v", gotCols, wantCols)
		}
	}
}
