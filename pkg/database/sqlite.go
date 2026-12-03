package database

import (
	"database/sql"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/leandronunes07/cnpj-rfb/pkg/config"
	"github.com/leandronunes07/cnpj-rfb/pkg/schema"
	_ "modernc.org/sqlite"
)

type SQLiteDriver struct {
	cfg *config.Config
	db  *sql.DB
}

func NewSQLiteDriver(cfg *config.Config) *SQLiteDriver {
	return &SQLiteDriver{cfg: cfg}
}

func (s *SQLiteDriver) Connect() error {
	dsn := fmt.Sprintf("%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=temp_store(MEMORY)&_pragma=busy_timeout(5000)&_txlock=immediate", s.cfg.DBFile)

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("failed opening sqlite database at %s: %w", s.cfg.DBFile, err)
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.Ping(); err != nil {
		return fmt.Errorf("failed connecting to sqlite db: %w", err)
	}

	s.db = db
	log.Printf("[SQLite] Conectado com sucesso em %s (WAL Mode ativado)", s.cfg.DBFile)
	return nil
}

func (s *SQLiteDriver) Close() error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *SQLiteDriver) InitSchema() error {
	createMetaTable := `
	CREATE TABLE IF NOT EXISTS etl_metadata (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		data_month TEXT NOT NULL,
		processed_at DATETIME DEFAULT CURRENT_TIMESTAMP
	);
	CREATE TABLE IF NOT EXISTS etl_processed_files (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		data_month TEXT NOT NULL,
		filename TEXT NOT NULL,
		status TEXT NOT NULL,
		processed_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		run_id TEXT NOT NULL DEFAULT '',
		owner TEXT NOT NULL DEFAULT '',
		claimed_at DATETIME,
		finished_at DATETIME
	);
	CREATE UNIQUE INDEX IF NOT EXISTS uq_etl_files_month_file ON etl_processed_files(data_month, filename);`
	if _, err := s.db.Exec(createMetaTable); err != nil {
		return fmt.Errorf("failed creating etl_metadata/etl_processed_files tables: %w", err)
	}

	// Migrate databases created before the claim/ownership columns existed:
	// adding the columns is additive and safe. The unique index above cannot
	// be created on a legacy table that still has duplicate (month,file)
	// rows, so rerun the index creation after the migration and skip it (with
	// a warning) if legacy duplicates are still present — the claim logic
	// itself tolerates them by taking the latest row.
	if err := s.migrateProcessedFilesSchema(); err != nil {
		return err
	}

	for _, t := range schema.Tables {
		var colDefs []string
		for _, col := range t.Columns {
			sqType := "TEXT"
			switch col.Type {
			case "INTEGER":
				sqType = "INTEGER"
			case "NUMERIC":
				sqType = "REAL"
			}
			colDefs = append(colDefs, fmt.Sprintf("%s %s", col.Name, sqType))
		}

		var primaryKeyClause string
		if t.Name == "empresa" {
			primaryKeyClause = ", PRIMARY KEY (cnpj_basico)"
		} else if t.Name == "estabelecimento" {
			primaryKeyClause = ", PRIMARY KEY (cnpj_basico, cnpj_ordem, cnpj_dv)"
		} else if t.Name == "simples" {
			primaryKeyClause = ", PRIMARY KEY (cnpj_basico)"
		} else if len(t.Columns) > 0 && t.Columns[0].Name == "codigo" {
			primaryKeyClause = ", PRIMARY KEY (codigo)"
		}

		ddl := fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (%s%s);", t.Name, strings.Join(colDefs, ", "), primaryKeyClause)
		if _, err := s.db.Exec(ddl); err != nil {
			return fmt.Errorf("failed creating table %s: %w", t.Name, err)
		}
	}

	createView := `
	CREATE VIEW IF NOT EXISTS vw_cnpj_completo AS
	SELECT 
		e.cnpj_basico || e.cnpj_ordem || e.cnpj_dv AS cnpj,
		emp.razao_social,
		e.nome_fantasia,
		e.situacao_cadastral,
		moti.descricao AS motivo_situacao_cadastral,
		e.uf,
		mun.descricao AS municipio,
		cnae.descricao AS cnae_fiscal_principal_descricao,
		e.cnae_fiscal_principal,
		nat.descricao AS natureza_juridica,
		e.correio_eletronico,
		e.telefone_1,
		s.opcao_pelo_simples,
		s.opcao_mei
	FROM estabelecimento e
	LEFT JOIN empresa emp ON e.cnpj_basico = emp.cnpj_basico
	LEFT JOIN simples s ON e.cnpj_basico = s.cnpj_basico
	LEFT JOIN cnae cnae ON e.cnae_fiscal_principal = cnae.codigo
	LEFT JOIN municipio mun ON e.municipio = mun.codigo
	LEFT JOIN motivo_situacao_cadastral moti ON e.motivo_situacao_cadastral = moti.codigo
	LEFT JOIN natureza_juridica nat ON emp.natureza_juridica = nat.codigo;`
	if _, err := s.db.Exec(createView); err != nil {
		log.Printf("[SQLite] Warning ao criar view vw_cnpj_completo: %v", err)
	}

	log.Println("[SQLite] DDL, Schemas e Views inicializados com sucesso.")
	return nil
}

func (s *SQLiteDriver) EnsureIndexes() error {
	indexes := []string{
		"CREATE INDEX IF NOT EXISTS idx_empresa_cnpj ON empresa(cnpj_basico);",
		"CREATE INDEX IF NOT EXISTS idx_empresa_razao ON empresa(razao_social);",
		"CREATE INDEX IF NOT EXISTS idx_estabelecimento_cnpj ON estabelecimento(cnpj_basico);",
		"CREATE INDEX IF NOT EXISTS idx_estabelecimento_uf ON estabelecimento(uf);",
		"CREATE INDEX IF NOT EXISTS idx_estabelecimento_municipio ON estabelecimento(municipio);",
		"CREATE INDEX IF NOT EXISTS idx_estabelecimento_cnae ON estabelecimento(cnae_fiscal_principal);",
		"CREATE INDEX IF NOT EXISTS idx_estabelecimento_situacao ON estabelecimento(situacao_cadastral);",
		"CREATE INDEX IF NOT EXISTS idx_estabelecimento_fantasia ON estabelecimento(nome_fantasia);",
		"CREATE INDEX IF NOT EXISTS idx_socios_cnpj ON socios(cnpj_basico);",
		"CREATE INDEX IF NOT EXISTS idx_simples_cnpj ON simples(cnpj_basico);",
		"CREATE INDEX IF NOT EXISTS idx_etl_files_month_file ON etl_processed_files(data_month, filename);",
	}

	log.Println("[SQLite] Garantindo índices secundários...")
	for _, idx := range indexes {
		if _, err := s.db.Exec(idx); err != nil {
			log.Printf("[SQLite] Warning ao criar índice: %v", err)
		}
	}
	log.Println("[SQLite] Índices secundários prontos.")
	return nil
}

func (s *SQLiteDriver) BatchLimit(numCols int) int {
	return placeholderBatchLimit(numCols, s.cfg.BatchSize, 32700)
}

func (s *SQLiteDriver) GetLatestProcessedMonth() (string, error) {
	var month string
	err := s.db.QueryRow("SELECT data_month FROM etl_metadata ORDER BY id DESC LIMIT 1").Scan(&month)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return month, nil
}

func (s *SQLiteDriver) SaveProcessedMonth(month string) error {
	_, err := s.db.Exec("INSERT INTO etl_metadata (data_month) VALUES (?)", month)
	return err
}

func (s *SQLiteDriver) IsFileProcessed(dataMonth string, filename string) (bool, error) {
	var count int
	err := s.db.QueryRow("SELECT COUNT(*) FROM etl_processed_files WHERE data_month = ? AND filename = ? AND status = 'SUCCESS'", dataMonth, filename).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *SQLiteDriver) GetFileStatus(dataMonth string, filename string) (string, error) {
	var status string
	err := s.db.QueryRow(
		"SELECT status FROM etl_processed_files WHERE data_month = ? AND filename = ? ORDER BY id DESC LIMIT 1",
		dataMonth, filename,
	).Scan(&status)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return status, nil
}

// ensureProcessedFilesColumns adds the run/owner/claim columns that older
// databases (created before claim-based ownership) don't have yet. It is
// additive and idempotent: PRAGMA table_info is read first so a column is
// only added when genuinely missing.
func (s *SQLiteDriver) ensureProcessedFilesColumns() error {
	cols := map[string]string{
		"run_id":      "TEXT NOT NULL DEFAULT ''",
		"owner":       "TEXT NOT NULL DEFAULT ''",
		"claimed_at":  "DATETIME",
		"finished_at": "DATETIME",
	}

	existing := map[string]bool{}
	rows, err := s.db.Query("PRAGMA table_info(etl_processed_files)")
	if err != nil {
		return fmt.Errorf("failed reading etl_processed_files schema: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return err
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for name, def := range cols {
		if existing[name] {
			continue
		}
		if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE etl_processed_files ADD COLUMN %s %s", name, def)); err != nil {
			return fmt.Errorf("failed adding column %s to etl_processed_files: %w", name, err)
		}
	}
	return nil
}

func (s *SQLiteDriver) migrateProcessedFilesSchema() error {
	if err := s.ensureProcessedFilesColumns(); err != nil {
		return err
	}
	// Collapse legacy duplicate (month,file) rows (previous versions allowed
	// repeated INSERTs with no uniqueness) so the unique claim index can be
	// created. Keep the strongest status (SUCCESS beats everything, since a
	// SUCCESS is a terminal outcome that must gate re-import) and the newest
	// row's details.
	_, err := s.db.Exec(`
		DELETE FROM etl_processed_files
		WHERE id NOT IN (
			SELECT MAX(id) FROM etl_processed_files GROUP BY data_month, filename
		)
		AND NOT EXISTS (
			SELECT 1 FROM etl_processed_files f
			WHERE f.data_month = etl_processed_files.data_month
			  AND f.filename = etl_processed_files.filename
			  AND f.status = 'SUCCESS'
		);
	`)
	if err != nil {
		log.Printf("[SQLite] Warning ao deduplicar etl_processed_files: %v", err)
	}
	if _, err := s.db.Exec("CREATE UNIQUE INDEX IF NOT EXISTS uq_etl_files_month_file ON etl_processed_files(data_month, filename);"); err != nil {
		log.Printf("[SQLite] Warning: não foi possível criar índice único de arquivos (duplicatas legadas?): %v", err)
	}
	return nil
}

// ClaimFile atomically reserves (data_month, filename) for runID/owner.
// SQLite serializes concurrently-visible transactions through its single
// writer connection (and the DSN's _txlock=immediate makes every Begin take
// the write lock up front), so two import workers racing to claim the same
// file produce exactly one winning INSERT. A file is claimable only when it
// has no row yet or when its row is a retryable FAILED terminal outcome.
// A SUCCESS row is terminal (never reimported); a CLAIMED/IN_PROGRESS row
// belongs to a live run (RecoverInterruptedRuns already released stale
// claims before any claiming happens), so both are refused — including this
// run's own earlier claim, making re-entry idempotent.
func (s *SQLiteDriver) ClaimFile(dataMonth string, filename string, runID string, owner string) (bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, fmt.Errorf("failed starting sqlite transaction: %w", err)
	}
	defer tx.Rollback()

	var status string
	err = tx.QueryRow(
		"SELECT status FROM etl_processed_files WHERE data_month = ? AND filename = ? ORDER BY id DESC LIMIT 1",
		dataMonth, filename,
	).Scan(&status)

	switch {
	case err == sql.ErrNoRows:
		// No record yet: claimable.
	case err != nil:
		return false, err
	case status == FileStatusFailed:
		// A previous run tried and failed; this run retries it.
	default:
		// SUCCESS (terminal) or a live CLAIMED/IN_PROGRESS claim (including
		// this run's own): not claimable.
		return false, nil
	}

	if _, err := tx.Exec(
		`INSERT INTO etl_processed_files (data_month, filename, status, run_id, owner, claimed_at)
		 VALUES (?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(data_month, filename) DO UPDATE SET
		   status = excluded.status,
		   run_id = excluded.run_id,
		   owner = excluded.owner,
		   claimed_at = excluded.claimed_at,
		   finished_at = NULL
		 WHERE etl_processed_files.status = 'FAILED'`,
		dataMonth, filename, FileStatusClaimed, runID, owner,
	); err != nil {
		return false, fmt.Errorf("failed recording file claim for %s: %w", filename, err)
	}

	return true, tx.Commit()
}

// MarkFileInProgress transitions an owned claim to IN_PROGRESS (import
// started). A no-op when the claim is no longer owned by runID.
func (s *SQLiteDriver) MarkFileInProgress(dataMonth string, filename string, runID string) error {
	_, err := s.db.Exec(
		`UPDATE etl_processed_files SET status = ?, claimed_at = claimed_at, finished_at = NULL
		 WHERE data_month = ? AND filename = ? AND run_id = ? AND status IN (?, ?)`,
		FileStatusInProgress, dataMonth, filename, runID, FileStatusClaimed, FileStatusInProgress,
	)
	return err
}

func (s *SQLiteDriver) MarkFileSuccess(dataMonth string, filename string, runID string) error {
	_, err := s.db.Exec(
		`UPDATE etl_processed_files SET status = ?, finished_at = CURRENT_TIMESTAMP
		 WHERE data_month = ? AND filename = ? AND run_id = ? AND status <> ?`,
		FileStatusSuccess, dataMonth, filename, runID, FileStatusSuccess,
	)
	return err
}

// MarkFileFailed records a FAILED terminal outcome for an owned claim. The
// row is kept (not deleted) so the file is visibly "tried and failed" and
// retried next run; ClaimFile accepts FAILED rows as claimable.
func (s *SQLiteDriver) MarkFileFailed(dataMonth string, filename string, runID string) error {
	_, err := s.db.Exec(
		`UPDATE etl_processed_files SET status = ?, finished_at = CURRENT_TIMESTAMP
		 WHERE data_month = ? AND filename = ? AND run_id = ? AND status <> ?`,
		FileStatusFailed, dataMonth, filename, runID, FileStatusSuccess,
	)
	return err
}

// RecoverInterruptedRuns releases every non-terminal claim that is owned by a
// different run AND has not been heartbeat-refreshed since staleBefore.
// SUCCESS rows are untouched; a live run's claims keep a fresh claimed_at and
// are left alone. The released files' rows are deleted (not marked FAILED):
// a dead run never reached a verdict, so the next run must treat them as
// genuinely pending.
func (s *SQLiteDriver) RecoverInterruptedRuns(currentRunID string, staleBefore time.Time) ([]InterruptedClaim, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("failed starting sqlite transaction: %w", err)
	}
	defer tx.Rollback()

	staleStr := staleBefore.UTC().Format(time.DateTime)
	rows, err := tx.Query(
		`SELECT filename, run_id FROM etl_processed_files
		 WHERE status IN (?, ?) AND run_id <> ?
		   AND (claimed_at IS NULL OR claimed_at < ?)`,
		FileStatusClaimed, FileStatusInProgress, currentRunID, staleStr,
	)
	if err != nil {
		return nil, err
	}

	var released []InterruptedClaim
	for rows.Next() {
		var claim InterruptedClaim
		if err := rows.Scan(&claim.Filename, &claim.RunID); err != nil {
			rows.Close()
			return nil, err
		}
		released = append(released, claim)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if len(released) == 0 {
		return nil, tx.Commit()
	}

	if _, err := tx.Exec(
		`DELETE FROM etl_processed_files
		 WHERE status IN (?, ?) AND run_id <> ?
		   AND (claimed_at IS NULL OR claimed_at < ?)`,
		FileStatusClaimed, FileStatusInProgress, currentRunID, staleStr,
	); err != nil {
		return nil, err
	}

	return released, tx.Commit()
}

// HeartbeatFileClaims refreshes claimed_at on this run's non-terminal claims.
func (s *SQLiteDriver) HeartbeatFileClaims(runID string) error {
	_, err := s.db.Exec(
		`UPDATE etl_processed_files SET claimed_at = CURRENT_TIMESTAMP
		 WHERE run_id = ? AND status IN (?, ?)`,
		runID, FileStatusClaimed, FileStatusInProgress,
	)
	return err
}

func (s *SQLiteDriver) LatestClaimMonth() (string, error) {
	var month string
	err := s.db.QueryRow("SELECT data_month FROM etl_processed_files ORDER BY data_month DESC LIMIT 1").Scan(&month)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return month, nil
}

func (s *SQLiteDriver) CountProcessedFiles(dataMonth string) (int64, error) {
	var count int64
	err := s.db.QueryRow(
		"SELECT COUNT(*) FROM etl_processed_files WHERE data_month = ? AND status = ?",
		dataMonth, FileStatusSuccess,
	).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *SQLiteDriver) GetClaimSummary(dataMonth string) (map[string]int64, error) {
	rows, err := s.db.Query(
		"SELECT status, COUNT(*) FROM etl_processed_files WHERE data_month = ? GROUP BY status",
		dataMonth,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	summary := map[string]int64{}
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, err
		}
		summary[status] = n
	}
	return summary, rows.Err()
}

// SaveProcessedFile records a terminal outcome for a file outside the
// claim/run model — kept for callers that just want to mark a file done
// (e.g. tests and one-off tooling). A SUCCESS here is the same terminal
// row IsFileProcessed/CountProcessedFiles read, so it correctly gates
// re-import. The pipeline itself uses ClaimFile + MarkFileSuccess.
func (s *SQLiteDriver) SaveProcessedFile(dataMonth string, filename string, status string) error {
	_, err := s.db.Exec(
		`INSERT INTO etl_processed_files (data_month, filename, status, finished_at)
		 VALUES (?, ?, ?, CURRENT_TIMESTAMP)
		 ON CONFLICT(data_month, filename) DO UPDATE SET
		   status = excluded.status,
		   finished_at = excluded.finished_at`,
		dataMonth, filename, status,
	)
	return err
}

func (s *SQLiteDriver) InsertBatch(table schema.TableSpec, rows [][]string) error {
	if len(rows) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed starting sqlite transaction: %w", err)
	}
	defer tx.Rollback()

	cols := make([]string, len(table.Columns))
	for i, c := range table.Columns {
		cols[i] = c.Name
	}

	numCols := len(table.Columns)
	valueStrings := make([]string, 0, len(rows))
	valueArgs := make([]interface{}, 0, len(rows)*numCols)

	for _, row := range rows {
		placeholders := make([]string, numCols)
		for cIdx := 0; cIdx < numCols; cIdx++ {
			placeholders[cIdx] = "?"

			var val string
			if cIdx < len(row) {
				val = row[cIdx]
			}
			valueArgs = append(valueArgs, sanitizeValueSQLite(val, table.Columns[cIdx].Type))
		}
		valueStrings = append(valueStrings, fmt.Sprintf("(%s)", strings.Join(placeholders, ", ")))
	}

	stmtStr := fmt.Sprintf("INSERT OR IGNORE INTO %s (%s) VALUES %s", table.Name, strings.Join(cols, ", "), strings.Join(valueStrings, ", "))

	if _, err := tx.Exec(stmtStr, valueArgs...); err != nil {
		return fmt.Errorf("bulk insert error in table %s: %w", table.Name, err)
	}

	return tx.Commit()
}

// UpsertBatchTracked falls back to plain InsertBatch — change tracking
// (etl_change_log-based, matching MySQLDriver.UpsertBatchTracked) isn't
// implemented for SQLite yet (also inherited as-is by DuckDBDriver, which
// embeds *SQLiteDriver). Rows still insert correctly, they just won't
// produce change-log entries or update an existing row's changed fields.
func (s *SQLiteDriver) UpsertBatchTracked(table schema.TableSpec, rows [][]string, competencia string) error {
	return s.InsertBatch(table, rows)
}

// GetChangeHistory returns no history — see UpsertBatchTracked above.
func (s *SQLiteDriver) GetChangeHistory(cnpjBasico string) ([]ChangeLogEntry, error) {
	return nil, nil
}

func (s *SQLiteDriver) GetCNPJ(cleanCNPJ string) (map[string]interface{}, error) {
	if len(cleanCNPJ) < 14 {
		return nil, fmt.Errorf("CNPJ deve ter 14 caracteres")
	}

	cnpjBasico := cleanCNPJ[:8]
	cnpjOrdem := cleanCNPJ[8:12]
	cnpjDV := cleanCNPJ[12:14]

	query := `
	SELECT 
		e.cnpj_basico || e.cnpj_ordem || e.cnpj_dv AS cnpj,
		emp.razao_social,
		e.nome_fantasia,
		e.situacao_cadastral,
		e.data_inicio_atividade,
		e.uf,
		e.municipio,
		e.tipo_logradouro,
		e.logradouro,
		e.numero,
		e.complemento,
		e.bairro,
		e.cep,
		e.ddd_1,
		e.telefone_1,
		e.correio_eletronico,
		COALESCE(s.opcao_pelo_simples, 'N') AS opcao_pelo_simples,
		COALESCE(s.opcao_mei, 'N') AS opcao_mei
	FROM estabelecimento e
	LEFT JOIN empresa emp ON e.cnpj_basico = emp.cnpj_basico
	LEFT JOIN simples s ON e.cnpj_basico = s.cnpj_basico
	WHERE e.cnpj_basico = ? AND e.cnpj_ordem = ? AND e.cnpj_dv = ?
	LIMIT 1;`

	row := s.db.QueryRow(query, cnpjBasico, cnpjOrdem, cnpjDV)

	var cnpjOut, razao, fantasia, uf, tpLog, lograd, num, comp, bairro, cep, ddd1, tel1, email, simplesOpt, meiOpt sql.NullString
	var sitCad, munic, dtInicio sql.NullInt64

	err := row.Scan(
		&cnpjOut, &razao, &fantasia, &sitCad, &dtInicio, &uf, &munic,
		&tpLog, &lograd, &num, &comp, &bairro, &cep, &ddd1, &tel1, &email,
		&simplesOpt, &meiOpt,
	)

	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("CNPJ não encontrado")
	}
	if err != nil {
		return nil, err
	}

	result := map[string]interface{}{
		"cnpj":                  cnpjOut.String,
		"razao_social":          razao.String,
		"nome_fantasia":         fantasia.String,
		"situacao_cadastral":    sitCad.Int64,
		"data_inicio_atividade": dtInicio.Int64,
		"uf":                    uf.String,
		"municipio":             munic.Int64,
		"logradouro":            fmt.Sprintf("%s %s, %s %s", tpLog.String, lograd.String, num.String, comp.String),
		"bairro":                bairro.String,
		"cep":                   cep.String,
		"telefone":              fmt.Sprintf("(%s) %s", ddd1.String, tel1.String),
		"email":                 email.String,
		"opcao_simples":         simplesOpt.String,
		"opcao_mei":             meiOpt.String,
	}

	return result, nil
}

func (s *SQLiteDriver) SearchCNPJ(query string, uf string, limit int) ([]map[string]interface{}, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}

	whereClause := "WHERE (LOWER(emp.razao_social) LIKE ? OR LOWER(e.nome_fantasia) LIKE ?)"
	args := []interface{}{"%" + strings.ToLower(query) + "%", "%" + strings.ToLower(query) + "%"}

	if uf != "" {
		whereClause += " AND e.uf = ?"
		args = append(args, strings.ToUpper(uf))
	}

	sqlStr := fmt.Sprintf(`
	SELECT 
		e.cnpj_basico || e.cnpj_ordem || e.cnpj_dv AS cnpj,
		emp.razao_social,
		e.nome_fantasia,
		e.uf,
		e.cnae_fiscal_principal
	FROM estabelecimento e
	LEFT JOIN empresa emp ON e.cnpj_basico = emp.cnpj_basico
	%s
	LIMIT %d;`, whereClause, limit)

	rows, err := s.db.Query(sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var results []map[string]interface{}
	for rows.Next() {
		var cnpj, razao, fantasia, ufVal sql.NullString
		var cnae sql.NullInt64
		if err := rows.Scan(&cnpj, &razao, &fantasia, &ufVal, &cnae); err == nil {
			results = append(results, map[string]interface{}{
				"cnpj":          cnpj.String,
				"razao_social":  razao.String,
				"nome_fantasia": fantasia.String,
				"uf":            ufVal.String,
				"cnae":          cnae.Int64,
			})
		}
	}

	return results, nil
}

func (s *SQLiteDriver) GetStats() (map[string]interface{}, error) {
	var totalEmpresas, totalEstab, totalSocios int64

	_ = s.db.QueryRow("SELECT COUNT(*) FROM empresa").Scan(&totalEmpresas)
	_ = s.db.QueryRow("SELECT COUNT(*) FROM estabelecimento").Scan(&totalEstab)
	_ = s.db.QueryRow("SELECT COUNT(*) FROM socios").Scan(&totalSocios)

	latestMonth, _ := s.GetLatestProcessedMonth()

	return map[string]interface{}{
		"total_empresas":         totalEmpresas,
		"total_estabelecimentos": totalEstab,
		"total_socios":           totalSocios,
		"ultima_competencia":     latestMonth,
		"driver":                 "SQLite / Turso",
	}, nil
}

func (s *SQLiteDriver) GetSearchDocuments(offset, limit int) ([]SearchDocument, bool, error) {
	query := `
	SELECT
		e.cnpj_basico || e.cnpj_ordem || e.cnpj_dv AS cnpj,
		emp.razao_social,
		e.nome_fantasia,
		e.uf,
		e.cnae_fiscal_principal
	FROM estabelecimento e
	LEFT JOIN empresa emp ON e.cnpj_basico = emp.cnpj_basico
	ORDER BY e.cnpj_basico, e.cnpj_ordem, e.cnpj_dv
	LIMIT ? OFFSET ?;`

	rows, err := s.db.Query(query, limit+1, offset)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	return scanSearchDocuments(rows, limit)
}

func sanitizeValueSQLite(val string, colType string) interface{} {
	val = strings.TrimSpace(val)
	if val == "" {
		return nil
	}
	if colType == "NUMERIC" {
		val = strings.ReplaceAll(val, ",", ".")
		num, err := strconv.ParseFloat(val, 64)
		if err != nil {
			return nil
		}
		return num
	}
	if colType == "INTEGER" {
		num, err := strconv.Atoi(val)
		if err != nil {
			return nil
		}
		return num
	}
	return val
}
