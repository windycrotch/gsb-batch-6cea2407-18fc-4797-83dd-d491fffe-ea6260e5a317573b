package main

import (
	"database/sql"

	"github.com/chararch/gobatch"
)

// buildChunkJob constructs the demo job: a single chunk-oriented step with a
// small chunk size so a stop can land mid-stream and several committed chunks
// exist before it.
func buildChunkJob(db *sql.DB, name string, writer gobatch.Writer) gobatch.Job {
	reader := &sourceItemReader{db: db}
	step := gobatch.NewStep("chunk_process_step").
		Reader(reader).
		Processor(&itemProcessor{}).
		Writer(writer).
		ChunkSize(5).
		Build()
	return gobatch.NewJob(name, step).Build()
}

// jobRow is a snapshot of a BATCH_JOB_EXECUTION row for assertions.
type jobRow struct {
	Id      int64
	Status  string
	Version int64
}

// stepRow is a snapshot of the latest BATCH_STEP_EXECUTION row for a step.
type stepRow struct {
	Id             int64
	JobExecutionId int64
	Status         string
	CommitCount    int64
	ReadCount      int64
	WriteCount     int64
	FilterCount    int64
	Version        int64
	ExecContext    string
}

func queryJobRows(db *sql.DB) ([]jobRow, error) {
	rows, err := db.Query("SELECT JOB_EXECUTION_ID, STATUS, VERSION FROM BATCH_JOB_EXECUTION ORDER BY JOB_EXECUTION_ID")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]jobRow, 0)
	for rows.Next() {
		var r jobRow
		if err = rows.Scan(&r.Id, &r.Status, &r.Version); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryStepRows(db *sql.DB) ([]stepRow, error) {
	rows, err := db.Query("SELECT STEP_EXECUTION_ID, JOB_EXECUTION_ID, STATUS, COMMIT_COUNT, READ_COUNT, WRITE_COUNT, FILTER_COUNT, VERSION, EXECUTION_CONTEXT FROM BATCH_STEP_EXECUTION ORDER BY STEP_EXECUTION_ID")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]stepRow, 0)
	for rows.Next() {
		var r stepRow
		if err = rows.Scan(&r.Id, &r.JobExecutionId, &r.Status, &r.CommitCount, &r.ReadCount, &r.WriteCount, &r.FilterCount, &r.Version, &r.ExecContext); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func queryLatestStep(db *sql.DB) (*stepRow, error) {
	rows, err := queryStepRows(db)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[len(rows)-1], nil
}

func countProcessed(db *sql.DB) (int, error) {
	var n int
	err := db.QueryRow("SELECT COUNT(*) FROM demo_processed_item").Scan(&n)
	return n, err
}

func countFilteredSource(db *sql.DB) (int, error) {
	var n int
	err := db.QueryRow("SELECT COUNT(*) FROM demo_source_item WHERE FILTER_FLAG=1").Scan(&n)
	return n, err
}

// coverageDiff compares the set of written item ids against the set of source
// ids that should have been written (non-filtered). It returns the count of
// expected ids missing from the output and any unexpected/duplicate ids.
// duplicateCount is derived separately since PK prevents true duplicates; the
// extra count covers ids outside the expected set.
func coverageDiff(db *sql.DB, total, filterEvery int) (missing, extra int, err error) {
	expected := make(map[int64]bool)
	for i := 1; i <= total; i++ {
		if filterEvery == 0 || i%filterEvery != 0 {
			expected[int64(i)] = true
		}
	}
	rows, err := db.Query("SELECT ITEM_ID FROM demo_processed_item")
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	seen := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return 0, 0, err
		}
		if !expected[id] {
			extra++
		}
		seen[id] = true
	}
	for id := range expected {
		if !seen[id] {
			missing++
		}
	}
	return missing, extra, rows.Err()
}
