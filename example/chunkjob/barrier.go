package main

import (
	"sync"

	"github.com/chararch/gobatch"
)

// barrierWriter wraps the real writer and blocks inside Write once, while an
// external goroutine performs a stop/save operation. It makes the
// "stop request racing with an in-flight step save" interleaving deterministic
// instead of relying on timing luck.
//
// The barrier only blocks the chunk that has reached `blockAtCommit`
// committed chunks; everything else passes straight through.
type barrierWriter struct {
	inner         gobatch.Writer
	mu            sync.Mutex
	blockAtCommit int64
	blockOnce     sync.Once
	blockEntered  chan struct{}
	release       chan struct{}
	armed         bool
}

func newBarrierWriter(inner gobatch.Writer, blockAtCommit int64) *barrierWriter {
	return &barrierWriter{
		inner:         inner,
		blockAtCommit: blockAtCommit,
		blockEntered:  make(chan struct{}),
		release:       make(chan struct{}),
	}
}

// arm enables the barrier for the next matching chunk.
func (b *barrierWriter) arm() {
	b.mu.Lock()
	b.armed = true
	b.mu.Unlock()
}

// entered returns a channel closed when the writer is inside the blocked Write.
func (b *barrierWriter) entered() <-chan struct{} { return b.blockEntered }

// unblock releases the blocked Write.
func (b *barrierWriter) unblock() { close(b.release) }

func (b *barrierWriter) Open(execution *gobatch.StepExecution) gobatch.BatchError {
	if oc, ok := b.inner.(gobatch.OpenCloser); ok {
		return oc.Open(execution)
	}
	return nil
}

func (b *barrierWriter) Close(execution *gobatch.StepExecution) gobatch.BatchError {
	if oc, ok := b.inner.(gobatch.OpenCloser); ok {
		return oc.Close(execution)
	}
	return nil
}

func (b *barrierWriter) Write(items []interface{}, chunkCtx *gobatch.ChunkContext) gobatch.BatchError {
	b.mu.Lock()
	shouldBlock := b.armed && chunkCtx.StepExecution.CommitCount == b.blockAtCommit
	b.mu.Unlock()
	if shouldBlock {
		b.blockOnce.Do(func() {
			close(b.blockEntered)
			<-b.release
			b.mu.Lock()
			b.armed = false
			b.mu.Unlock()
		})
	}
	return b.inner.Write(items, chunkCtx)
}
