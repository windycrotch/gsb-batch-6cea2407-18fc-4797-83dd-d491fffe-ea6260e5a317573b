package sinks

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/elastiflow/pipelines/datastreams"
)

// BatchSinker is a generic sink that collects items of type T into batches.
// When a batch reaches a configured size, it is flushed to a user-provided
// function for processing. It is designed to be used as a terminal stage in a pipeline.
//
// Shutdown semantics:
//
//   - Full batches are dispatched to onFlush in their own goroutine as soon
//     as they reach batchSize, preserving arrival order within each batch and
//     the contiguous batch boundaries of the input.
//   - When Sink is torn down — either because the context is canceled or
//     because the upstream output channel is closed — a single unified
//     shutdown routine waits for every in-flight full-batch flush and then
//     delivers the remaining sub-batch synchronously. The terminal batch is
//     delivered exactly once, even if cancellation and channel closure become
//     observable at the same time.
//   - Each batch handed to onFlush owns its backing array, so an asynchronous
//     flush can never observe items appended to a later batch (no aliasing,
//     duplication, or loss between batches).
//   - Errors returned by onFlush are recorded in a lossless internal buffer
//     and forwarded to errs by a dedicated relay goroutine using blocking
//     sends. The flush and shutdown paths only append to the buffer and kick
//     the relay, so a slow, unbuffered, or not-yet-drained error channel can
//     never block or delay shutdown. Failures stay observable immediately
//     via Errors/DrainErrors and are also delivered to errs once the caller
//     drains it (including after Close/Wait).
type BatchSinker[T any] struct {
	onFlush func(context.Context, []T) error
	batch   []T
	errs    chan error

	// flushWg tracks full-batch flush goroutines that were dispatched
	// asynchronously. The terminal (sub-)batch flush is executed synchronously
	// by the shutdown routine and is therefore not tracked here.
	flushWg sync.WaitGroup

	// shutdownOnce guarantees that the terminal flush runs at most once.
	// The Sink loop has two shutdown entry points (context cancellation and
	// upstream channel closure); the Once makes the exactly-once contract
	// explicit and robust against both branches becoming ready simultaneously.
	shutdownOnce sync.Once

	// pending is the number of items currently held in batch (not yet handed
	// to a flush). It is maintained atomically so Len can be polled safely.
	pending atomic.Int64

	// Error observation is decoupled from the flush/shutdown path:
	//
	//   - errBuf is the authoritative, lossless record of every flush error.
	//     It is guarded by errMu and exposed via Errors/DrainErrors.
	//   - errWake is a coalesced kick signal (capacity 1) for the relay.
	//   - The relay forwards retained errors to the user-provided errs
	//     channel with blocking sends. Because the relay — not the flush or
	//     shutdown goroutine — performs those sends, a slow, unbuffered, or
	//     not-yet-being-read error channel can never stall BatchSinker.Sink
	//     or pipeline shutdown. Errors remain fully deliverable to errs when
	//     the caller drains it (including after Close/Wait), and are always
	//     available synchronously through Errors.
	errMu        sync.Mutex
	errBuf       []error
	errForwarded int
	errWake      chan struct{}
	relayOnce    sync.Once
}

// NewBatchSinker creates and returns a new BatchSinker.
//
// **Parameters:**
//   - `onFlush`: The function to call when a batch is ready for processing.
//   - `batchSize`: The number of items to collect in a batch before flushing.
//   - `errs`: The channel where any errors from the `onFlush` function will be sent.
func NewBatchSinker[T any](onFlush func(context.Context, []T) error, batchSize int, errs chan error) *BatchSinker[T] {
	return &BatchSinker[T]{
		onFlush: onFlush,
		batch:   make([]T, 0, batchSize),
		errs:    errs,
		errWake: make(chan struct{}, 1),
	}
}

// Sink consumes items from a DataStream, adding them to an internal batch.
// It flushes a full batch asynchronously in a new goroutine whenever the batch
// reaches its configured capacity. On shutdown — context cancellation or
// closure of the upstream channel — it waits for all asynchronous full-batch
// flushes, delivers the remaining items as one final batch exactly once, and
// only then returns.
//
// Sink always returns nil: flush failures are reported through the error
// channel and/or the sinker's Errors/DrainErrors accessors rather than as the
// Sink return value.
func (s *BatchSinker[T]) Sink(ctx context.Context, ds datastreams.DataStream[T]) error {
	out := ds.Out()
	for {
		select {
		case <-ctx.Done():
			s.shutdown(ctx)
			return nil
		case val, ok := <-out:
			if !ok {
				// Upstream channel closed: drain any remainder through the
				// same unified shutdown path as cancellation.
				s.shutdown(ctx)
				return nil
			}
			s.batch = append(s.batch, val)
			s.pending.Add(1)
			if len(s.batch) == cap(s.batch) {
				// Hand the full batch an independent backing array and reset
				// the accumulator before the flush goroutine runs.
				batch := s.Next()
				s.flushWg.Add(1)
				go func(batch []T) {
					defer s.flushWg.Done()
					s.flush(ctx, batch)
				}(batch)
			}
		}
	}
}

// shutdown is the single terminalization entry point. It is safe to invoke
// from either Sink shutdown branch (and concurrently, though Sink normally
// calls it from one loop goroutine): the sync.Once ensures the wait and the
// terminal flush happen exactly once.
func (s *BatchSinker[T]) shutdown(ctx context.Context) {
	s.shutdownOnce.Do(func() {
		// Ensure every already-dispatched full-batch flush has finished before
		// taking and delivering the remainder, so no batch overlaps another.
		s.flushWg.Wait()

		// Deliver the accumulated sub-batch (if any) synchronously so that
		// when Sink returns the final batch and its error reports are done.
		s.flush(ctx, s.Next())
	})
}

// flush executes the onFlush callback with the provided elements.
// If the callback returns an error, it is recorded and forwarded without
// blocking. This function does nothing if the element slice is empty.
func (s *BatchSinker[T]) flush(ctx context.Context, elems []T) {
	if len(elems) == 0 {
		return
	}
	if err := s.onFlush(ctx, elems); err != nil {
		s.reportError(err)
	}
}

// reportError records a flush error in the authoritative buffer and kicks
// the relay that forwards errors to the configured error channel. This method
// never blocks on the error channel: the buffer append and the coalesced
// wake signal are both non-blocking, so even the synchronous tail flush on
// the shutdown path cannot stall when errs is unbuffered, full, or unread.
func (s *BatchSinker[T]) reportError(err error) {
	if err == nil {
		return
	}

	s.errMu.Lock()
	s.errBuf = append(s.errBuf, err)
	s.errMu.Unlock()

	s.relayOnce.Do(func() { go s.runErrorRelay() })
	select {
	case s.errWake <- struct{}{}:
	default:
		// A wake is already pending; the relay re-scans the whole buffer on
		// its next pass and will pick up this error.
	}
}

// runErrorRelay forwards every retained error to the user-provided error
// channel. The blocking send lives here (not in a flush/shutdown goroutine),
// so backpressure from a slow or absent reader only parks this relay. When
// the caller drains errs after Close/Wait, the parked forwards complete and
// all failures become observable through the channel as well.
func (s *BatchSinker[T]) runErrorRelay() {
	for {
		<-s.errWake

		for {
			s.errMu.Lock()
			pending := s.errBuf[s.errForwarded:]
			s.errForwarded = len(s.errBuf)
			s.errMu.Unlock()

			if len(pending) == 0 {
				break
			}
			for _, err := range pending {
				if s.errs != nil {
					s.errs <- err
				}
			}
		}
	}
}

// Errors returns a snapshot copy of every flush error observed by this
// sinker. This is the synchronous, lossless observation point for the
// insufficient-error-buffer / no-reader shutdown case: the returned slice is
// complete as soon as Sink has returned (all flushes, including the terminal
// batch, have finished recording).
//
// Errors already forwarded to the configured error channel may also be read
// there; the two observation paths may overlap.
func (s *BatchSinker[T]) Errors() []error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	out := make([]error, len(s.errBuf))
	copy(out, s.errBuf)
	return out
}

// DrainErrors returns all observed flush errors and clears the retained
// buffer. Errors already handed to the relay for forwarding to the configured
// error channel are not removed from that channel.
func (s *BatchSinker[T]) DrainErrors() []error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	out := s.errBuf
	s.errBuf = nil
	s.errForwarded = 0
	return out
}

// Len returns the number of items currently accumulated in the pending
// (not yet flushed) batch. It is intended for observability and deterministic
// shutdown tests.
func (s *BatchSinker[T]) Len() int {
	return int(s.pending.Load())
}

// Next returns the current batch and resets the internal batch slice with a
// fresh backing array for the next set of items. The returned batch is an
// independent slice: callers may retain it and flush it asynchronously while
// the sink continues accumulating new items without aliasing or corrupting
// the returned batch.
func (s *BatchSinker[T]) Next() []T {
	next := s.batch
	s.batch = make([]T, 0, cap(next))
	s.pending.Add(-int64(len(next)))
	return next
}
