package main

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

// openDB opens the local MySQL connection used by both the gobatch framework
// metadata tables and the demo business tables.
// parseTime is required so DATETIME columns scan into time.Time; the framework
// schema relies on permissive sql_mode (zero-date defaults), which the
// container is started with.
func openDB(dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(10)
	db.SetConnMaxLifetime(time.Hour)
	if err = db.Ping(); err != nil {
		return nil, fmt.Errorf("ping mysql failed: %w", err)
	}
	return db, nil
}

// resetData wipes business data and all gobatch metadata so every scenario
// starts from a deterministic, empty state.
func resetData(db *sql.DB) error {
	stmts := []string{
		"DELETE FROM demo_processed_item",
		"DELETE FROM demo_source_item",
		"DELETE FROM BATCH_STEP_EXECUTION",
		"DELETE FROM BATCH_STEP_CONTEXT",
		"DELETE FROM BATCH_JOB_CONTEXT",
		"DELETE FROM BATCH_JOB_EXECUTION",
		"DELETE FROM BATCH_JOB_INSTANCE",
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("reset statement %q failed: %w", s, err)
		}
	}
	return nil
}

// seedSource inserts `total` items. Every filterEvery-th item is flagged and
// must be counted as filtered (not written) by the chunk step.
func seedSource(db *sql.DB, total, filterEvery int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare("INSERT INTO demo_source_item(ITEM_ID, ITEM_CODE, ITEM_PAYLOAD, FILTER_FLAG) VALUES(?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i := 1; i <= total; i++ {
		flag := 0
		if filterEvery > 0 && i%filterEvery == 0 {
			flag = 1
		}
		if _, err = stmt.Exec(int64(i), fmt.Sprintf("code-%04d", i), fmt.Sprintf("payload-%d", i), flag); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}
