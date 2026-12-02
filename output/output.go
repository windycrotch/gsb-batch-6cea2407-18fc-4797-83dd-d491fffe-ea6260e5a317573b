package output

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/chainbound/apollo/db"
	"github.com/chainbound/apollo/generate"
	"github.com/chainbound/apollo/log"
	"github.com/rs/zerolog"
	"github.com/zclconf/go-cty/cty"
)

// WriteMeta carries optional deduplication metadata for a result row.
type WriteMeta struct {
	// Key uniquely identifies the source record (e.g. block hash + log index).
	// When set, the handler guarantees the same key is never written twice
	// within the process (and, for the database sink, across restarts via the
	// durable deduplication table).
	Key string
}

type OutputHandler struct {
	stdout bool
	csv    *CsvHandler
	db     *db.DB

	// mu guards tables, columnOrders and seenKeys. The per-sink writers have
	// their own finer-grained locks.
	mu sync.Mutex

	// tables keeps track of which tables have been created
	tables map[string]bool
	// columnOrders holds the stable save-block column order per query.
	columnOrders map[string][]string
	// seenKeys is the in-process exactly-once guard keyed by query name.
	seenKeys map[string]map[string]struct{}

	logger zerolog.Logger
}

func NewOutputHandler() *OutputHandler {
	return &OutputHandler{
		tables:       make(map[string]bool),
		columnOrders: make(map[string][]string),
		seenKeys:     make(map[string]map[string]struct{}),
		logger:       log.NewLogger("output"),
	}
}

func (o *OutputHandler) WithDB(db *db.DB) *OutputHandler {
	o.logger.Trace().Str("name", db.Settings.Name).Msg("running with db output")
	o.db = db
	return o
}

func (o *OutputHandler) WithStdOut() *OutputHandler {
	o.logger.Trace().Msg("running with stdout output")
	o.stdout = true
	return o
}

func (o *OutputHandler) WithCsv(csv *CsvHandler) *OutputHandler {
	o.logger.Trace().Msg("running with csv output")
	o.csv = csv
	return o
}

// RegisterColumns registers the stable, schema-declared column order for a
// query. It must be called before the query produces its first result.
func (o *OutputHandler) RegisterColumns(orders map[string][]string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for name, cols := range orders {
		o.columnOrders[name] = cols
	}
}

// RegisterColumnOrder registers the stable column order for one query.
func (o *OutputHandler) RegisterColumnOrder(name string, columns []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.columnOrders[name] = columns
}

// Close flushes and closes every output sink. Safe to call multiple times.
func (o *OutputHandler) Close() error {
	var firstErr error
	if o.csv != nil {
		if err := o.csv.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if o.db != nil {
		if err := o.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (o *OutputHandler) LogMap(m map[string]cty.Value) {
	fmt.Println()
	for k, v := range convertCtyMap(m) {
		o.logger.Info().Msg(fmt.Sprintf("%s: %s", k, v))
	}
}

func convertCtyMap(m map[string]cty.Value) map[string]string {
	new := make(map[string]string)
	for k, v := range m {
		switch v.Type() {
		case cty.Number:
			new[k] = v.AsBigFloat().String()

		case cty.String:
			new[k] = v.AsString()

		case cty.Bool:
			if v.True() {
				new[k] = "true"
			} else {
				new[k] = "false"
			}
		}
	}

	return new
}

// HandleResult takes a map of the final results (from the `save` block), and
// writes it to the preferred output options. If DB output is selected, it will
// create the table if it doesn't exist yet. If CSV is selected, it will create
// (or append to) the file.
func (o *OutputHandler) HandleResult(name string, res map[string]cty.Value) error {
	return o.HandleResultWithMeta(context.Background(), name, res, WriteMeta{})
}

// HandleResultWithMeta is the idempotent variant of HandleResult. Rows carrying
// the same Meta.Key for the same query are written at most once. The key is
// claimed before the writes so concurrent callers cannot both pass the dedup
// check; if a write fails the claim is released so a retry can succeed.
func (o *OutputHandler) HandleResultWithMeta(ctx context.Context, name string, res map[string]cty.Value, meta WriteMeta) (err error) {
	o.mu.Lock()
	var keys map[string]struct{}
	if meta.Key != "" {
		keys = o.seenKeys[name]
		if keys == nil {
			keys = make(map[string]struct{})
			o.seenKeys[name] = keys
		}
		if _, dup := keys[meta.Key]; dup {
			o.mu.Unlock()
			o.logger.Trace().Str("query", name).Str("key", meta.Key).Msg("skipping duplicate result")
			return nil
		}
		// Claim the key immediately.
		keys[meta.Key] = struct{}{}
	}
	order := o.columnOrders[name]
	created := !o.tables[name]
	o.mu.Unlock()

	committed := false
	defer func() {
		if !committed && meta.Key != "" {
			o.unmarkSeen(name, meta.Key)
		}
	}()

	if o.stdout {
		o.LogMap(res)
	}

	strRes := convertCtyMap(res)

	// Persistence must run to completion even when the run context is canceled
	// by an interrupt or a sibling query's fatal failure: the supervisor waits
	// for in-flight commits, and writes own their own timeout. This mirrors the
	// legacy DB insert path, which derives its context from Background.
	writeCtx := ctx
	if o.db != nil {
		timeout := o.db.Settings.DefaultTimeout
		if timeout <= 0 {
			timeout = 20 * time.Second
		}
		var cancelWrite context.CancelFunc
		writeCtx, cancelWrite = context.WithTimeout(context.Background(), timeout)
		defer cancelWrite()
	}

	if o.db != nil {
		if created {
			var createErr error
			if len(order) > 0 {
				createErr = o.db.CreateTableOrdered(writeCtx, name, res, order)
			} else {
				createErr = o.db.CreateTable(writeCtx, name, res)
			}
			if createErr != nil {
				return createErr
			}

			o.mu.Lock()
			o.tables[name] = true
			o.mu.Unlock()
		}

		if meta.Key != "" {
			dup, insertErr := o.db.InsertResultKeyed(writeCtx, name, strRes, orderedStringKeys(strRes, order), meta.Key)
			if insertErr != nil {
				return insertErr
			}
			if dup {
				// The durable dedup table already records this source row
				// (e.g. replay after a process restart). The in-memory claim
				// stays so the row is not appended to CSV again.
				committed = true
				return nil
			}
		} else {
			if insertErr := o.db.InsertResult(name, strRes); insertErr != nil {
				return insertErr
			}
		}
	}

	if o.csv != nil {
		if writeErr := o.csv.WriteRow(name, res, strRes, order); writeErr != nil {
			return writeErr
		}
	}

	committed = true
	return nil
}

func (o *OutputHandler) unmarkSeen(name, key string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if keys, ok := o.seenKeys[name]; ok {
		delete(keys, key)
	}
}

// orderedStringKeys returns the map keys in the stable schema order, followed
// by any remaining keys in sorted order.
func orderedStringKeys(m map[string]string, order []string) []string {
	seen := make(map[string]bool, len(m))
	cols := make([]string, 0, len(m))
	for _, k := range order {
		if _, ok := m[k]; ok && !seen[k] {
			cols = append(cols, k)
			seen[k] = true
		}
	}

	remaining := make([]string, 0)
	for k := range m {
		if !seen[k] {
			remaining = append(remaining, k)
		}
	}
	sort.Strings(remaining)
	return append(cols, remaining...)
}

type csvFile struct {
	file   *os.File
	writer *csv.Writer
	header []string
	mu     sync.Mutex
}

type CsvHandler struct {
	// mu guards files and headers maps.
	mu    sync.Mutex
	files map[string]*csvFile
}

func NewCsvHandler() *CsvHandler {
	return &CsvHandler{
		files: make(map[string]*csvFile),
	}
}

// AddCsv creates (or truncates, for backward compatibility with the legacy
// API) the CSV file for a query and writes the header generated from cols.
// New code should use WriteRow, which appends safely and keeps a stable header.
func (c *CsvHandler) AddCsv(name string, cols map[string]cty.Value) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	f, err := os.Create(name + ".csv")
	if err != nil {
		return err
	}

	w := csv.NewWriter(f)
	header := generate.GenerateCsvHeader(cols)
	if err := w.Write(header); err != nil {
		_ = f.Close()
		return err
	}
	w.Flush()
	if err := w.Error(); err != nil {
		_ = f.Close()
		return err
	}

	c.files[name] = &csvFile{file: f, writer: w, header: header}
	return nil
}

// Ensure opens the CSV for `name`, creating it with a stable header when it is
// new or empty. Existing files are appended to and their header is read back
// (or the registered order is used) so retries and restarts never produce a
// second header line or reorder columns.
func (c *CsvHandler) Ensure(name string, cols map[string]cty.Value, order []string) (*csvFile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if cf, ok := c.files[name]; ok {
		return cf, nil
	}

	path := name + ".csv"
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		return nil, err
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	cf := &csvFile{file: f}

	if info.Size() == 0 {
		header := order
		if len(header) == 0 {
			header = sortedCtyKeys(cols)
		}
		cf.header = header

		w := csv.NewWriter(f)
		if err := w.Write(header); err != nil {
			_ = f.Close()
			return nil, err
		}
		w.Flush()
		if err := w.Error(); err != nil {
			_ = f.Close()
			return nil, err
		}
		cf.writer = w
	} else {
		// Append to an existing file: recover its header so row alignment
		// matches what was written previously.
		reader := csv.NewReader(f)
		header, err := reader.Read()
		if err != nil {
			// Fall back to the registered/schema order.
			if len(order) > 0 {
				header = order
			} else {
				header = sortedCtyKeys(cols)
			}
		}
		cf.header = header
		cf.writer = csv.NewWriter(f)
	}

	c.files[name] = cf
	return cf, nil
}

// WriteRow aligns the row values to the stable header and appends one CSV
// record, flushing immediately so a crash or non-zero exit keeps the row.
func (c *CsvHandler) WriteRow(name string, cols map[string]cty.Value, row map[string]string, order []string) error {
	cf, err := c.Ensure(name, cols, order)
	if err != nil {
		return err
	}

	cf.mu.Lock()
	defer cf.mu.Unlock()

	entries := make([]string, len(cf.header))
	for k, v := range row {
		for i, h := range cf.header {
			if k == h {
				entries[i] = v
				break
			}
		}
	}

	if err := cf.writer.Write(entries); err != nil {
		return err
	}
	cf.writer.Flush()
	return cf.writer.Error()
}

// Close flushes all writers and closes all CSV files.
func (c *CsvHandler) Close() error {
	c.mu.Lock()
	files := c.files
	c.files = make(map[string]*csvFile)
	c.mu.Unlock()

	var firstErr error
	for name, cf := range files {
		cf.mu.Lock()
		cf.writer.Flush()
		if err := cf.writer.Error(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("flushing csv %s: %w", name, err)
		}
		if err := cf.file.Close(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("closing csv %s: %w", name, err)
		}
		cf.mu.Unlock()
	}
	return firstErr
}

func (c *CsvHandler) generateCsvEntry(name string, res map[string]string) []string {
	header := c.files[name].header
	entries := make([]string, len(header))

	// This loop makes sure the entries (which are not of a set order)
	// are written in the correct order determined by the header.
	for k, v := range res {
		for i, h := range header {
			if k == h {
				entries[i] = fmt.Sprint(v)
			}
		}
	}

	return entries
}

func sortedCtyKeys(cols map[string]cty.Value) []string {
	keys := make([]string, 0, len(cols))
	for k := range cols {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
