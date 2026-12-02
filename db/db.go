package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/chainbound/apollo/generate"
	"github.com/chainbound/apollo/log"
	_ "github.com/lib/pq"
	"github.com/rs/zerolog"
	"github.com/zclconf/go-cty/cty"
)

var (
	ErrNotConnected = errors.New("not connected to database, use Connect() or check if DB is accessible")
)

// DedupTable stores the identity keys of rows already written to any query
// table. It makes retries and process restarts idempotent at the database
// boundary without adding columns to the user-facing query tables.
const DedupTable = "apollo_write_dedup"

// DbSettings contains the database connection settings read from the
// YAML configuration file, and also an optional default timeout.
type DbSettings struct {
	User           string `yaml:"user"`
	Password       string `yaml:"password"`
	Name           string `yaml:"name"`
	Host           string `yaml:"host"`
	DefaultTimeout time.Duration
}

type DB struct {
	Settings DbSettings
	// pdb wraps the underlying sql connection
	pdb     *sql.DB
	connStr string
	logger  zerolog.Logger

	dedupMu    sync.Mutex
	dedupReady bool
}

func NewDB(s DbSettings) *DB {
	if s.DefaultTimeout <= 0 {
		s.DefaultTimeout = 20 * time.Second
	}
	connStr := fmt.Sprintf("postgresql://%s:%s@%s/%s?sslmode=disable&connect_timeout=5", s.User, s.Password, s.Host, s.Name)

	return &DB{
		Settings: s,
		connStr:  connStr,
		logger:   log.NewLogger("db"),
	}
}

func (db *DB) Connect() (*DB, error) {
	pdb, err := sql.Open("postgres", db.connStr)
	if err != nil {
		return nil, err
	}

	db.pdb = pdb
	if !db.IsConnected() {
		return nil, fmt.Errorf("can't connect to db at %s", db.connStr)
	}

	db.logger.Debug().Str("conn_str", db.connStr).Msg("connected to db")

	return db, nil
}

func (db *DB) Ping(ctx context.Context) error {
	return db.pdb.PingContext(ctx)
}

func (db *DB) IsConnected() bool {
	if db.pdb == nil {
		return false
	} else {
		return db.pdb.Ping() == nil
	}
}

// Close closes the underlying connection pool.
func (db *DB) Close() error {
	if db.pdb == nil {
		return nil
	}
	return db.pdb.Close()
}

// CreateTable creates the table with `name` if it does not exist yet. `cols`
// contains the results, which are used to determine the column types. The
// statement is non-destructive so retries/restarts keep existing rows.
func (db *DB) CreateTable(ctx context.Context, name string, cols map[string]cty.Value) error {
	ddl, err := generate.GenerateCreateDDL(name, cols)
	if err != nil {
		return err
	}

	db.logger.Trace().Str("ddl", ddl).Msg("generated create stmt")
	_, err = db.pdb.ExecContext(ctx, ddl)
	if err != nil {
		return fmt.Errorf("creating table: %w", err)
	}

	db.logger.Debug().Str("table_name", name).Msg("created table")

	return nil
}

// CreateTableOrdered is like CreateTable but emits columns in the stable
// schema-declared order.
func (db *DB) CreateTableOrdered(ctx context.Context, name string, cols map[string]cty.Value, order []string) error {
	ddl, err := generate.GenerateCreateDDLOrdered(name, cols, order)
	if err != nil {
		return err
	}

	db.logger.Trace().Str("ddl", ddl).Msg("generated ordered create stmt")
	_, err = db.pdb.ExecContext(ctx, ddl)
	if err != nil {
		return fmt.Errorf("creating table: %w", err)
	}

	db.logger.Debug().Str("table_name", name).Msg("created table ordered")

	return nil
}

// EnsureDedupTable creates the cross-query deduplication table if missing.
// The DDL is issued at most once per DB instance after a successful creation;
// a failed attempt is retried on the next call. CREATE TABLE IF NOT EXISTS is
// safe to race across concurrent queries.
func (db *DB) EnsureDedupTable(ctx context.Context) error {
	db.dedupMu.Lock()
	ready := db.dedupReady
	db.dedupMu.Unlock()
	if ready {
		return nil
	}

	ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
	query_name TEXT NOT NULL,
	dedup_key  TEXT NOT NULL,
	written_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (query_name, dedup_key)
);`, generate.QuoteIdent(DedupTable))

	if _, err := db.pdb.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("creating dedup table: %w", err)
	}

	db.dedupMu.Lock()
	db.dedupReady = true
	db.dedupMu.Unlock()
	return nil
}

// InsertResult converts the result map into the table with name `name`.
func (db *DB) InsertResult(name string, toInsert map[string]string) error {
	ctx, cancel := context.WithTimeout(context.Background(), db.Settings.DefaultTimeout)
	defer cancel()

	ddl := generate.GenerateInsertSQL(name, toInsert)
	db.logger.Trace().Str("ddl", ddl).Msg("generated insert stmt")

	_, err := db.pdb.ExecContext(ctx, ddl)
	if err != nil {
		return fmt.Errorf("inserting result: %w", err)
	}

	db.logger.Debug().Str("table_name", name).Msg("inserted result")
	return nil
}

// InsertResultKeyed atomically inserts a row and records its dedup key.
//
// It runs in a single transaction: the dedup key is claimed first with
// ON CONFLICT DO NOTHING; if the key was already present the call returns
// duplicate=true and the data row is skipped. Otherwise the data row is
// inserted and the transaction commits, so a failure never leaves a claimed
// key without its data row (and vice versa). Columns are written in the
// stable `order` (with any extra map keys appended sorted).
func (db *DB) InsertResultKeyed(ctx context.Context, name string, toInsert map[string]string, order []string, key string) (duplicate bool, err error) {
	insertCtx, cancel := context.WithTimeout(ctx, db.Settings.DefaultTimeout)
	defer cancel()

	if err := db.EnsureDedupTable(insertCtx); err != nil {
		return false, err
	}

	tx, err := db.pdb.BeginTx(insertCtx, nil)
	if err != nil {
		return false, fmt.Errorf("begin dedup tx: %w", err)
	}
	defer func() {
		// Rollback after commit is a no-op; on error paths it releases the tx.
		_ = tx.Rollback()
	}()

	claim := fmt.Sprintf(
		`INSERT INTO %s (query_name, dedup_key) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		generate.QuoteIdent(DedupTable),
	)
	res, err := tx.ExecContext(insertCtx, claim, name, key)
	if err != nil {
		return false, fmt.Errorf("claiming dedup key: %w", err)
	}

	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("reading dedup rows affected: %w", err)
	}
	if affected == 0 {
		if err := tx.Rollback(); err != nil {
			db.logger.Warn().Err(err).Msg("rollback after duplicate dedup key")
		}
		return true, nil
	}

	cols := orderedKeys(toInsert, order)
	stmt := generate.BuildParameterizedInsert(name, cols)
	args := make([]any, len(cols))
	for i, col := range cols {
		args[i] = toInsert[col]
	}

	db.logger.Trace().Str("table_name", name).Str("key", key).Str("stmt", stmt).Msg("generated keyed insert")

	if _, err := tx.ExecContext(insertCtx, stmt, args...); err != nil {
		return false, fmt.Errorf("inserting result: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("committing keyed insert: %w", err)
	}

	db.logger.Debug().Str("table_name", name).Str("key", key).Msg("inserted keyed result")
	return false, nil
}

// orderedKeys returns the map keys in the stable order, appending any missing
// keys in sorted order.
func orderedKeys(m map[string]string, order []string) []string {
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
