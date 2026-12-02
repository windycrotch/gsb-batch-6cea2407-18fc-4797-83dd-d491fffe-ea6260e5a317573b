package main

import (
	"time"

	"github.com/chararch/gobatch"
)

// slowWriter adds a fixed delay to every chunk write so a stop request issued
// from another goroutine reliably lands while the step still has unprocessed
// chunks ahead of it.
type slowWriter struct {
	inner         gobatch.Writer
	perChunkDelay time.Duration
}

func (w *slowWriter) Open(execution *gobatch.StepExecution) gobatch.BatchError {
	if oc, ok := w.inner.(gobatch.OpenCloser); ok {
		return oc.Open(execution)
	}
	return nil
}

func (w *slowWriter) Close(execution *gobatch.StepExecution) gobatch.BatchError {
	if oc, ok := w.inner.(gobatch.OpenCloser); ok {
		return oc.Close(execution)
	}
	return nil
}

func (w *slowWriter) Write(items []interface{}, chunkCtx *gobatch.ChunkContext) gobatch.BatchError {
	time.Sleep(w.perChunkDelay)
	return w.inner.Write(items, chunkCtx)
}
