package main

import (
	"database/sql"
	"fmt"

	"github.com/chararch/gobatch"
)

type debugReader struct{ db *sql.DB }

func (r *debugReader) ReadKeys() ([]interface{}, error) {
	rows, err := r.db.Query("SELECT ITEM_ID FROM demo_source_item ORDER BY ITEM_ID ASC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]interface{}, 0)
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			return nil, err
		}
		keys = append(keys, id)
	}
	return keys, rows.Err()
}

func (r *debugReader) ReadItem(key interface{}) (interface{}, error) {
	var id int64
	switch k := key.(type) {
	case int64:
		id = k
	case float64:
		id = int64(k)
	}
	fmt.Printf("  READ item id=%d\n", id)
	return id, nil
}

type debugWriter struct{}

func (debugWriter) Open(e *gobatch.StepExecution) gobatch.BatchError { return nil }
func (debugWriter) Close(e *gobatch.StepExecution) gobatch.BatchError { return nil }
func (debugWriter) Write(items []interface{}, ctx *gobatch.ChunkContext) gobatch.BatchError {
	tx := ctx.Tx.(*sql.Tx)
	for _, it := range items {
		id := it.(int64)
		fmt.Printf("  WRITE item id=%d\n", id)
		if _, err := tx.Exec("INSERT INTO demo_processed_item(ITEM_ID, ITEM_CODE, PROCESSED_BY) VALUES(?, ?, ?)", id, fmt.Sprintf("c-%d", id), "debug"); err != nil {
			return gobatch.NewBatchError(gobatch.ErrCodeDbFail, "insert %d failed", id, err)
		}
	}
	return nil
}

type debugProcessor struct{}

func (debugProcessor) Process(item interface{}, ctx *gobatch.ChunkContext) (interface{}, gobatch.BatchError) {
	id := item.(int64)
	if id%4 == 0 {
		return nil, nil
	}
	return item, nil
}

// runDebug is invoked from a hidden command to trace read/write ordering.
func runDebug(dsn string) error {
	database, err := openDB(dsn)
	if err != nil {
		return err
	}
	defer database.Close()
	if err = resetData(database); err != nil {
		return err
	}
	if err = seedSource(database, 20, 4); err != nil {
		return err
	}
	gobatch.SetDB(database)
	step := gobatch.NewStep("debug_step").
		Reader(&debugReader{db: database}).
		Processor(debugProcessor{}).
		Writer(debugWriter{}).
		ChunkSize(5).
		Build()
	job := gobatch.NewJob("debug_job", step).Build()
	if err = gobatch.Register(job); err != nil {
		return err
	}
	defer gobatch.Unregister(job)
	_, err = gobatch.Start(ctx, "debug_job", `{"x":1}`)
	return err
}
