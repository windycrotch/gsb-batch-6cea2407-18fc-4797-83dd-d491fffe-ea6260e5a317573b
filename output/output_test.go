package output

import (
	"context"
	"encoding/csv"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/zclconf/go-cty/cty"
)

func chdirTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	return dir
}

func readCSVRecords(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	records, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func saveRow() map[string]cty.Value {
	return map[string]cty.Value{
		"block":     cty.NumberIntVal(42),
		"tx_hash":   cty.StringVal("0xtx"),
		"from_addr": cty.StringVal("0xfrom"),
		"to_addr":   cty.StringVal("0xto"),
		"amount":    cty.NumberFloatVal(123.5),
	}
}

// TestCsvStableColumnOrderAndKeyDedup verifies the header follows the
// registered schema order, rows align to it, and replaying the same key does
// not append a duplicate line.
func TestCsvStableColumnOrderAndKeyDedup(t *testing.T) {
	chdirTemp(t)

	h := NewOutputHandler().WithCsv(NewCsvHandler())
	order := []string{"block", "tx_hash", "from_addr", "to_addr", "amount"}
	h.RegisterColumnOrder("transfers", order)

	ctx := context.Background()
	row := saveRow()

	if err := h.HandleResultWithMeta(ctx, "transfers", row, WriteMeta{Key: "log-1-0"}); err != nil {
		t.Fatal(err)
	}

	// Replay the same source record (e.g. shard retry / bridge overlap),
	// even with a different evaluated payload, must be a no-op.
	replay := saveRow()
	replay["amount"] = cty.NumberFloatVal(999)
	if err := h.HandleResultWithMeta(ctx, "transfers", replay, WriteMeta{Key: "log-1-0"}); err != nil {
		t.Fatal(err)
	}

	// A different source record is written.
	row2 := saveRow()
	row2["block"] = cty.NumberIntVal(43)
	if err := h.HandleResultWithMeta(ctx, "transfers", row2, WriteMeta{Key: "log-2-0"}); err != nil {
		t.Fatal(err)
	}

	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	records := readCSVRecords(t, "transfers.csv")
	if len(records) != 3 {
		t.Fatalf("want header + 2 rows (replay deduped), got %d records: %+v", len(records), records)
	}
	if got := strings.Join(records[0], ","); got != strings.Join(order, ",") {
		t.Fatalf("header order = %q, want %q", got, strings.Join(order, ","))
	}

	// First data row aligned to the declared order.
	wantFirst := []string{"42", "0xtx", "0xfrom", "0xto", "123.5"}
	if strings.Join(records[1], "|") != strings.Join(wantFirst, "|") {
		t.Fatalf("first row = %v, want %v", records[1], wantFirst)
	}
	if records[2][0] != "43" {
		t.Fatalf("second row block = %q, want 43", records[2][0])
	}
}

// TestCsvAppendAcrossInstances simulates a process restart: a new handler
// appends to the existing per-query CSV without rewriting the header or
// changing column order.
func TestCsvAppendAcrossInstances(t *testing.T) {
	dir := chdirTemp(t)
	order := []string{"block", "amount"}

	h1 := NewOutputHandler().WithCsv(NewCsvHandler())
	h1.RegisterColumnOrder("q", order)
	if err := h1.HandleResultWithMeta(context.Background(), "q",
		map[string]cty.Value{"block": cty.NumberIntVal(1), "amount": cty.NumberIntVal(10)},
		WriteMeta{Key: "k1"}); err != nil {
		t.Fatal(err)
	}
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}

	h2 := NewOutputHandler().WithCsv(NewCsvHandler())
	h2.RegisterColumnOrder("q", order)
	if err := h2.HandleResultWithMeta(context.Background(), "q",
		map[string]cty.Value{"block": cty.NumberIntVal(2), "amount": cty.NumberIntVal(20)},
		WriteMeta{Key: "k2"}); err != nil {
		t.Fatal(err)
	}
	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "q.csv")
	records := readCSVRecords(t, path)
	if len(records) != 3 {
		t.Fatalf("want one header + 2 rows across restart, got %d: %+v", len(records), records)
	}
	if records[0][0] != "block" || records[0][1] != "amount" {
		t.Fatalf("unexpected header: %v", records[0])
	}
	if records[1][0] != "1" || records[2][0] != "2" {
		t.Fatalf("rows out of order: %v %v", records[1], records[2])
	}
}

// TestCsvConcurrentSameKey verifies the atomic key claim prevents duplicate
// rows even when many callers race with the same key.
func TestCsvConcurrentSameKey(t *testing.T) {
	chdirTemp(t)
	h := NewOutputHandler().WithCsv(NewCsvHandler())
	h.RegisterColumnOrder("q", []string{"block"})

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.HandleResultWithMeta(context.Background(), "q",
				map[string]cty.Value{"block": cty.NumberIntVal(7)},
				WriteMeta{Key: "same-key"})
		}()
	}
	wg.Wait()
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}

	records := readCSVRecords(t, "q.csv")
	if len(records) != 2 {
		t.Fatalf("same key raced into %d data rows, want exactly 1: %+v", len(records)-1, records)
	}
}

// TestLegacyHandleResultStillWorks ensures the original no-meta API keeps
// writing CSV with a deterministic sorted header when no order is registered.
func TestLegacyHandleResultStillWorks(t *testing.T) {
	chdirTemp(t)
	h := NewOutputHandler().WithCsv(NewCsvHandler())
	if err := h.HandleResult("legacy", map[string]cty.Value{
		"zebra": cty.StringVal("z"),
		"alpha": cty.StringVal("a"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	records := readCSVRecords(t, "legacy.csv")
	if len(records) != 2 {
		t.Fatalf("want header+row, got %+v", records)
	}
	// Fallback header is sorted for determinism.
	if records[0][0] != "alpha" || records[0][1] != "zebra" {
		t.Fatalf("fallback header not sorted: %v", records[0])
	}
}
