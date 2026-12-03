package database

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/schema"
)

type DBDriver interface {
	Connect() error
	Close() error
	InitSchema() error
	// EnsureIndexes creates secondary (non-PK) indexes if they don't exist yet.
	// It is intentionally NOT part of InitSchema: building these indexes before
	// a bulk load makes every insert pay for index maintenance. The pipeline
	// calls this after loading data instead, so the first full backfill writes
	// against bare tables and indexes are built once, in bulk, at the end.
	EnsureIndexes() error
	// BatchLimit returns how many rows the pipeline should buffer per
	// InsertBatch call for a table with the given number of columns. Drivers
	// that bind rows to placeholders (Postgres/SQLite multi-row INSERT) must
	// keep this under their placeholder ceiling; drivers without that
	// constraint (MySQL via LOAD DATA, ClickHouse's row-by-row prepared
	// statement) are free to return a larger, memory-bound value instead.
	BatchLimit(numCols int) int
	GetLatestProcessedMonth() (string, error)
	SaveProcessedMonth(month string) error
	// ClaimFile atomically reserves one file of a given competência for a
	// specific pipeline run (runID) and import worker (owner). It returns
	// true only when this call actually created the claim; a file already
	// claimed by another run/worker returns false and must NOT be imported
	// by the caller. A file whose previous claim was part of a crashed or
	// interrupted run is legitimately re-claimable (see RecoverInterruptedRuns),
	// so "already claimed" means claimed by a live run, not merely present.
	//
	// The claim is the durable, per-file statement of ownership: from the
	// moment it is made until the file reaches a terminal state (SUCCESS or
	// FAILED), it is unambiguously owned by that runID. A claim left in
	// CLAIMED with no terminal outcome is the honest record of an
	// interrupted run — never passed off as success.
	ClaimFile(dataMonth string, filename string, runID string, owner string) (bool, error)
	// MarkFileInProgress transitions an owned claim to IN_PROGRESS once
	// import actually starts. It is purely informational (the durability
	// guarantee is the CLAIMED claim + terminal outcome); a no-op if the
	// claim is no longer owned by runID.
	MarkFileInProgress(dataMonth string, filename string, runID string) error
	// MarkFileSuccess records the terminal SUCCESS outcome for a file. Only
	// a run that still owns the claim may transition it; it is a no-op if
	// the ownership no longer matches (e.g. the claim was recovered by a
	// newer run after the original run was presumed dead).
	MarkFileSuccess(dataMonth string, filename string, runID string) error
	// MarkFileFailed records the terminal FAILED outcome for a file of a
	// run that owned the claim. Whether the claim row is kept as FAILED (so
	// the file is retried next run) or deleted is up to the driver; either
	// way the file must NOT count as processed.
	MarkFileFailed(dataMonth string, filename string, runID string) error
	// RecoverInterruptedRuns cleans up after runs that did not finish cleanly
	// (crash, hard kill before graceful shutdown could mark outcomes). Any
	// file still sitting in a non-terminal CLAIMED/IN_PROGRESS state that is
	// owned by a run other than currentRunID AND whose claim has not been
	// refreshed since staleBefore is reset to "unclaimed", so it re-enters
	// the pending set of the next run. The heartbeat (HeartbeatFileClaims)
	// keeps a live run's claims fresh, so a run that is merely slow — or a
	// second run racing after a lock TTL expired — is not mistaken for a
	// dead one. It returns the filenames it released so the caller can log
	// and clean up their leftover artifacts. Must be idempotent and must
	// never touch a SUCCESS row.
	RecoverInterruptedRuns(currentRunID string, staleBefore time.Time) ([]InterruptedClaim, error)
	// HeartbeatFileClaims refreshes claimed_at on every non-terminal claim
	// owned by runID. The pipeline calls it periodically while a run is in
	// flight so that RecoverInterruptedRuns (in another process) can tell a
	// live run apart from one that died without finishing.
	HeartbeatFileClaims(runID string) error
	// IsFileProcessed reports whether a file has a terminal SUCCESS outcome
	// (and therefore must not be imported again), for the given competência.
	IsFileProcessed(dataMonth string, filename string) (bool, error)
	// GetFileStatus returns the current claim status of a file for the given
	// competência (one of the FileStatus* constants), or "" if the file has
	// no record yet. Useful for operators and tests to inspect a file's
	// outcome directly instead of inferring it from counters.
	GetFileStatus(dataMonth string, filename string) (string, error)
	// CountProcessedFiles reports how many distinct files of a competência
	// reached a terminal SUCCESS outcome. This is the number the stats
	// endpoint exposes as "arquivos_processados", and it is derived from
	// the same terminal-outcome rows that gate re-import, so the reported
	// count and the import state can never disagree.
	CountProcessedFiles(dataMonth string) (int64, error)
	// LatestClaimMonth returns the most recent competência that has any
	// file claim/outcome row, or "" if there is none. The stats endpoint
	// uses it so its "arquivos_processados" reflects the competência that
	// is actually being worked on, even if the run has not yet written its
	// success marker to etl_metadata (e.g. it was stopped mid-run).
	LatestClaimMonth() (string, error)
	// GetClaimSummary returns a per-status breakdown of file claims for a
	// competência (e.g. CLAIMED / IN_PROGRESS / SUCCESS / FAILED), so
	// operators can tell "still being worked on" apart from "really done".
	GetClaimSummary(dataMonth string) (map[string]int64, error)
	InsertBatch(table schema.TableSpec, rows [][]string) error
	// UpsertBatchTracked behaves like InsertBatch for tables with a stable
	// natural key (empresa, estabelecimento, simples): a row whose primary
	// key doesn't exist yet is inserted exactly as InsertBatch would; a row
	// whose primary key already exists is compared field-by-field against
	// what's stored, and only updated (with each changed field recorded,
	// see GetChangeHistory) if something actually differs. Rows that match
	// exactly are skipped — no write at all — which is what keeps a monthly
	// reimport cheap: most companies don't change from one competência to
	// the next. Tables without tracking support fall back to plain
	// InsertBatch unchanged (see each driver for which tables it tracks).
	UpsertBatchTracked(table schema.TableSpec, rows [][]string, competencia string) error
	// GetChangeHistory returns the field-level changes UpsertBatchTracked
	// has recorded for a company (matched by its 8-digit cnpj_basico —
	// shared across all of its establishments), newest first. A driver that
	// doesn't implement tracking yet returns an empty slice, not an error.
	GetChangeHistory(cnpjBasico string) ([]ChangeLogEntry, error)
	GetCNPJ(cnpj string) (map[string]interface{}, error)
	SearchCNPJ(query string, uf string, limit int) ([]map[string]interface{}, error)
	GetStats() (map[string]interface{}, error)
	// GetSearchDocuments returns a page of denormalized, joined records for
	// bulk-exporting into an external search index (see pkg/search) — the
	// same estabelecimento+empresa join SearchCNPJ itself uses, just
	// paginated and without a query filter. hasMore reports whether another
	// call with a higher offset would return more rows.
	GetSearchDocuments(offset, limit int) (docs []SearchDocument, hasMore bool, err error)
}

// File claim statuses. These are the durable states each file moves through
// inside a single pipeline run: PENDING (no row yet, implicitly pending) →
// CLAIMED (reserved by one run/worker) → IN_PROGRESS (actively importing) →
// SUCCESS | FAILED (terminal). Only SUCCESS gates re-import; a leftover
// CLAIMED/IN_PROGRESS from a dead run is recovered and re-enters the pending
// set; FAILED means "tried and failed, retry next run" and, like a
// non-terminal claim, must never be reported as processed.
const (
	FileStatusClaimed    = "CLAIMED"
	FileStatusInProgress = "IN_PROGRESS"
	FileStatusSuccess    = "SUCCESS"
	FileStatusFailed     = "FAILED"
)

// InterruptedClaim describes a claim that had to be recovered from a run that
// did not finish cleanly, so the caller can remove that run's leftover
// download/extraction artifacts before the file is retried.
type InterruptedClaim struct {
	Filename string
	RunID    string
}

// SearchDocument is the flat, denormalized record exported to an external
// search index (pkg/search.Document mirrors this shape on the other side of
// that boundary — kept as two separate types so pkg/database doesn't need
// to import pkg/search).
type SearchDocument struct {
	CNPJ         string
	RazaoSocial  string
	NomeFantasia string
	UF           string
	CNAE         int64
}

// ChangeLogEntry is one recorded field-level change, produced by
// UpsertBatchTracked and read back by GetChangeHistory.
type ChangeLogEntry struct {
	Tabela      string    `json:"tabela"`
	Campo       string    `json:"campo"`
	ValorAntigo string    `json:"valor_antigo"`
	ValorNovo   string    `json:"valor_novo"`
	Competencia string    `json:"competencia"`
	DetectadoEm time.Time `json:"detectado_em"`
}

func NewDBDriver(cfg *config.Config) (DBDriver, error) {
	switch cfg.DBDriver {
	case "postgres":
		return NewPostgresDriver(cfg), nil
	case "mysql":
		return NewMySQLDriver(cfg), nil
	case "sqlite":
		return NewSQLiteDriver(cfg), nil
	case "turso", "duckdb":
		// NOTE: no native Turso/libSQL or DuckDB client is wired in yet.
		// Both currently fall back to a local SQLite file (see duckdb.go).
		return NewDuckDBDriver(cfg), nil
	case "clickhouse":
		return NewClickHouseDriver(cfg), nil
	default:
		return nil, fmt.Errorf("driver de banco não suportado: %s", cfg.DBDriver)
	}
}

// placeholderBatchLimit computes a safe row count for drivers that bind one
// placeholder per cell in a multi-row INSERT (Postgres, SQLite, and MySQL's
// INSERT-IGNORE fallback), so a single statement never exceeds the driver's
// placeholder ceiling.
func placeholderBatchLimit(numCols int, configuredBatchSize int, maxPlaceholders int) int {
	if numCols <= 0 {
		numCols = 1
	}
	limit := maxPlaceholders / numCols
	if limit == 0 {
		limit = 1
	}
	if configuredBatchSize > 0 && limit > configuredBatchSize {
		limit = configuredBatchSize
	}
	return limit
}

// scanSearchDocuments reads rows shaped (cnpj, razao_social, nome_fantasia,
// uf, cnae_fiscal_principal) — the common column order every driver's
// GetSearchDocuments query selects — into SearchDocuments. Callers request
// limit+1 rows from the database; this trims back to limit and reports
// whether that extra row existed (hasMore), so pagination doesn't need a
// separate COUNT(*) query.
func scanSearchDocuments(rows *sql.Rows, limit int) ([]SearchDocument, bool, error) {
	var docs []SearchDocument
	for rows.Next() {
		var cnpj, razao, fantasia, uf sql.NullString
		var cnae sql.NullInt64
		if err := rows.Scan(&cnpj, &razao, &fantasia, &uf, &cnae); err != nil {
			return nil, false, err
		}
		docs = append(docs, SearchDocument{
			CNPJ:         cnpj.String,
			RazaoSocial:  razao.String,
			NomeFantasia: fantasia.String,
			UF:           uf.String,
			CNAE:         cnae.Int64,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	hasMore := len(docs) > limit
	if hasMore {
		docs = docs[:limit]
	}
	return docs, hasMore, nil
}

func NullIfEmpty(val string) interface{} {
	if val == "" {
		return nil
	}
	return val
}
