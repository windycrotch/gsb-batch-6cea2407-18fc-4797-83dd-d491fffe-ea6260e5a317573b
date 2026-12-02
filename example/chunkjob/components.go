package main

import (
	"database/sql"

	"github.com/chararch/gobatch"
)

// sourceItemReader implements gobatch.ItemReader. ReadKeys loads the full,
// stable key list once; the framework stores it in the shared StepContext, so
// after a restart it is reloaded rather than re-queried. ReadItem loads one
// row by key inside each chunk transaction.
type sourceItemReader struct {
	db *sql.DB
}

type sourceItem struct {
	Id         int64
	Code       string
	Payload    string
	FilterFlag int
}

func (r *sourceItemReader) ReadKeys() ([]interface{}, error) {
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

func (r *sourceItemReader) ReadItem(key interface{}) (interface{}, error) {
	id, ok := key.(int64)
	if !ok {
		//JSON round-trip through the persisted context turns numbers into
		//float64; the framework rehydrates context as map[string]interface{}.
		if f, ok2 := key.(float64); ok2 {
			id = int64(f)
			ok = true
		}
	}
	if !ok {
		return nil, gobatch.NewBatchError(gobatch.ErrCodeGeneral, "unsupported key type:%T", key)
	}
	item := &sourceItem{}
	err := r.db.QueryRow("SELECT ITEM_ID, ITEM_CODE, ITEM_PAYLOAD, FILTER_FLAG FROM demo_source_item WHERE ITEM_ID=?", id).
		Scan(&item.Id, &item.Code, &item.Payload, &item.FilterFlag)
	if err != nil {
		return nil, err
	}
	//Return a fresh pointer each call; reusing a package-level object would
	//make every item in a chunk alias the last row (duplicate-key on write).
	return &sourceItem{Id: item.Id, Code: item.Code, Payload: item.Payload, FilterFlag: item.FilterFlag}, nil
}

// itemProcessor filters flagged rows (returns nil -> framework counts them as
// filtered) and otherwise passes the item through.
type itemProcessor struct{}

func (p *itemProcessor) Process(item interface{}, chunkCtx *gobatch.ChunkContext) (interface{}, gobatch.BatchError) {
	it, ok := item.(*sourceItem)
	if !ok {
		return nil, gobatch.NewBatchError(gobatch.ErrCodeGeneral, "unexpected item type:%T", item)
	}
	if it.FilterFlag == 1 {
		return nil, nil
	}
	return it, nil
}

// itemWriter inserts processed items inside the chunk transaction. The
// primary key on demo_processed_item makes any double-processing fail loudly;
// the INSERT itself is deliberately not "INSERT IGNORE", so overlapping
// ranges cannot be hidden.
type itemWriter struct{}

func (w *itemWriter) Open(execution *gobatch.StepExecution) gobatch.BatchError { return nil }
func (w *itemWriter) Close(execution *gobatch.StepExecution) gobatch.BatchError { return nil }

func (w *itemWriter) Write(items []interface{}, chunkCtx *gobatch.ChunkContext) gobatch.BatchError {
	tx, ok := chunkCtx.Tx.(*sql.Tx)
	if !ok {
		return gobatch.NewBatchError(gobatch.ErrCodeGeneral, "chunk tx is not *sql.Tx:%T", chunkCtx.Tx)
	}
	stmt, err := tx.Prepare("INSERT INTO demo_processed_item(ITEM_ID, ITEM_CODE, PROCESSED_BY) VALUES(?, ?, ?)")
	if err != nil {
		return gobatch.NewBatchError(gobatch.ErrCodeDbFail, "prepare insert failed", err)
	}
	defer stmt.Close()
	for _, it := range items {
		si := it.(*sourceItem)
		if _, err = stmt.Exec(si.Id, si.Code, "chunk_step"); err != nil {
			return gobatch.NewBatchError(gobatch.ErrCodeDbFail, "insert processed item failed, id:%v", si.Id, err)
		}
	}
	return nil
}
