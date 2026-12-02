package sinks

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errShutdownBatch is the sentinel flush failure used by shutdown tests.
var errShutdownBatch = errors.New("simulated batch flush failure")

// batchRecorder is a thread-safe onFlush replacement that records every
// delivered batch as an independent copy.
type batchRecorder struct {
	mu      sync.Mutex
	batches [][]int
	calls   atomic.Int64
	entered atomic.Int64

	// failEvery, when true, makes every flush return errShutdownBatch.
	failEvery bool
	// gate, when non-nil, blocks every flush after signalling entered until
	// the gate channel is closed. Used to hold an in-flight batch open while
	// the sink accumulates and dispatches later batches.
	gate <-chan struct{}
}

func (r *batchRecorder) flush(_ context.Context, batch []int) error {
	r.calls.Add(1)
	r.entered.Add(1)
	if r.gate != nil {
		<-r.gate
	}
	cp := append([]int(nil), batch...)
	r.mu.Lock()
	r.batches = append(r.batches, cp)
	r.mu.Unlock()
	if r.failEvery {
		return errShutdownBatch
	}
	return nil
}

func (r *batchRecorder) snapshot() [][]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]int, len(r.batches))
	for i, b := range r.batches {
		out[i] = append([]int(nil), b...)
	}
	return out
}

func (r *batchRecorder) recordedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.batches)
}

// runSinkAsync starts Sink in a goroutine and returns a channel closed when
// Sink returns.
func runSinkAsync(t *testing.T, s *BatchSinker[int], ctx context.Context, ds datastreams.DataStream[int]) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_ = s.Sink(ctx, ds)
		close(done)
	}()
	return done
}

func waitSinkDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("BatchSinker.Sink did not return within 30s: %s", what)
	}
}

func assertEventually(t *testing.T, condition func() bool, what string) {
	t.Helper()
	require.Eventually(t, condition, 15*time.Second, 5*time.Millisecond, what)
}

func flattenBatches(batches [][]int) []int {
	var out []int
	for _, b := range batches {
		out = append(out, b...)
	}
	return out
}

// drainErrorChannel reads exactly n errors from errs within a generous
// timeout. It models the caller draining the error channel AFTER shutdown
// has completed; the sinker's error relay completes the blocking forwards.
func drainErrorChannel(t *testing.T, errs <-chan error, n int) []error {
	t.Helper()
	out := make([]error, 0, n)
	deadline := time.After(30 * time.Second)
	for len(out) < n {
		select {
		case e, ok := <-errs:
			if !ok {
				t.Fatalf("error channel closed after %d/%d errors", len(out), n)
			}
			out = append(out, e)
		case <-deadline:
			t.Fatalf("timed out draining error channel: got %d/%d errors", len(out), n)
		}
	}
	return out
}

// TestBatchSinker_ChannelClose_TailDeliveredOnce covers acceptance A1:
// two full batches plus a half batch, then upstream channel closure.
func TestBatchSinker_ChannelClose_TailDeliveredOnce(t *testing.T) {
	const batchSize = 4
	input := []int{1, 2, 3, 4, 5, 6, 7, 8, 9} // 2 full batches + tail of 1

	rec := &batchRecorder{}
	errs := make(chan error, 16)
	sinker := NewBatchSinker(rec.flush, batchSize, errs)

	in := make(chan int, len(input))
	ds := datastreams.New[int](context.Background(), in, errs)
	for _, v := range input {
		in <- v
	}
	close(in)

	require.NoError(t, sinker.Sink(context.Background(), ds))

	want := [][]int{{1, 2, 3, 4}, {5, 6, 7, 8}, {9}}
	got := rec.snapshot()
	require.Len(t, got, len(want), "expected exactly three delivered batches")
	assert.ElementsMatch(t, want, got, "batch partition must match the batch-size convention")
	for i := range want {
		assert.Contains(t, got, want[i], "batch %v must be delivered intact and in-order", want[i])
	}
	// Full batches are flushed concurrently, so their onFlush completion
	// order is not part of the contract; every element must still be covered
	// exactly once and each batch must be the expected contiguous chunk.
	assert.ElementsMatch(t, input, flattenBatches(got), "no element may be duplicated or lost")
	assert.Equal(t, 0, sinker.Len(), "all items must be flushed")
	assert.Empty(t, sinker.Errors())

	select {
	case e := <-errs:
		t.Fatalf("unexpected error on error channel: %v", e)
	default:
	}
}

// TestBatchSinker_Cancel_TailDeliveredOnce covers acceptance A2:
// one full batch plus a half batch, then context cancellation. The scenario is
// repeated to shake out scheduling races.
func TestBatchSinker_Cancel_TailDeliveredOnce(t *testing.T) {
	for iter := 0; iter < 25; iter++ {
		t.Run(fmt.Sprintf("iter-%02d", iter), func(t *testing.T) {
			const batchSize = 4
			input := []int{1, 2, 3, 4, 5, 6} // 1 full batch + tail of 2

			rec := &batchRecorder{}
			errs := make(chan error, 16)
			sinker := NewBatchSinker(rec.flush, batchSize, errs)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			in := make(chan int, len(input))
			ds := datastreams.New[int](ctx, in, errs)
			done := runSinkAsync(t, sinker, ctx, ds)

			for _, v := range input {
				in <- v
			}
			// Deterministic barrier: the full batch has been dispatched and
			// the two tail items are sitting in the pending accumulator.
			assertEventually(t, func() bool {
				return rec.calls.Load() >= 1 && sinker.Len() == 2
			}, "full batch flushed and half batch pending")

			cancel()
			waitSinkDone(t, done, "cancel shutdown")

			want := [][]int{{1, 2, 3, 4}, {5, 6}}
			got := rec.snapshot()
			require.Len(t, got, 2, "full batch and cancel tail must each be delivered once")
			assert.ElementsMatch(t, want, got)
			assert.ElementsMatch(t, input, flattenBatches(got))
			assert.Equal(t, 0, sinker.Len())
			assert.Empty(t, sinker.Errors())
		})
	}
}

// TestBatchSinker_CancelAndCloseRace_TailOnce covers acceptance A8:
// cancellation and upstream closure are triggered concurrently after the
// half batch is pending. The terminal batch must be delivered exactly once.
func TestBatchSinker_CancelAndCloseRace_TailOnce(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		t.Run(fmt.Sprintf("race-%02d", iter), func(t *testing.T) {
			const batchSize = 3
			input := []int{1, 2, 3, 4, 5} // 1 full batch + tail of 2

			rec := &batchRecorder{}
			errs := make(chan error, 16)
			sinker := NewBatchSinker(rec.flush, batchSize, errs)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			in := make(chan int, len(input)+1)
			ds := datastreams.New[int](ctx, in, errs)
			done := runSinkAsync(t, sinker, ctx, ds)

			for _, v := range input {
				in <- v
			}
			assertEventually(t, func() bool {
				return rec.calls.Load() >= 1 && sinker.Len() == 2
			}, "full batch flushed and tail pending")

			// Both shutdown triggers fire at almost the same instant.
			go cancel()
			go close(in)

			waitSinkDone(t, done, "cancel/close race shutdown")

			want := [][]int{{1, 2, 3}, {4, 5}}
			got := rec.snapshot()
			require.Len(t, got, 2, "racing shutdown paths must not deliver the tail twice")
			assert.ElementsMatch(t, want, got)
			assert.ElementsMatch(t, input, flattenBatches(got), "race must not duplicate or lose elements")
			assert.Equal(t, 0, sinker.Len())
		})
	}
}

// TestBatchSinker_ErrorChannelBufferInsufficient covers acceptance A3:
// a zero-capacity error channel with no reader (or an undersized buffer)
// must never block shutdown, and every flush failure must remain observable.
func TestBatchSinker_ErrorChannelBufferInsufficient(t *testing.T) {
	t.Run("unbuffered channel read after shutdown delivers all failures", func(t *testing.T) {
		const batchSize = 2
		input := []int{1, 2, 3, 4, 5} // batches {1,2} {3,4} {5}, all fail

		rec := &batchRecorder{failEvery: true}
		errs := make(chan error) // capacity 0; no reader during shutdown
		sinker := NewBatchSinker(rec.flush, batchSize, errs)

		in := make(chan int, len(input))
		ds := datastreams.New[int](context.Background(), in, errs)
		for _, v := range input {
			in <- v
		}
		close(in)

		// Shutdown must return promptly even though the unbuffered error
		// channel has no reader yet (the relay isolates the blocking send).
		done := runSinkAsync(t, sinker, context.Background(), ds)
		waitSinkDone(t, done, "shutdown with unread unbuffered error channel")

		// The authoritative record is complete immediately after Sink returns.
		observed := sinker.Errors()
		require.Len(t, observed, 3, "all three failed batches must be retained")
		for _, err := range observed {
			assert.ErrorIs(t, err, errShutdownBatch)
		}
		assert.Equal(t, 3, rec.recordedCount(), "all batches (including failed ones) were attempted")

		// The mandated lifecycle: read the error channel only after shutdown.
		// The relay forwards the retained failures and unblocks on each read.
		forwarded := drainErrorChannel(t, errs, 3)
		for _, err := range forwarded {
			assert.ErrorIs(t, err, errShutdownBatch)
		}
	})

	t.Run("unbuffered channel with reader forwards every failure", func(t *testing.T) {
		const batchSize = 2
		input := []int{1, 2, 3, 4, 5} // 3 failing batches

		rec := &batchRecorder{failEvery: true}
		errs := make(chan error) // unbuffered, with a dedicated reader
		sinker := NewBatchSinker(rec.flush, batchSize, errs)

		const wantErrors = 3
		var readerWG sync.WaitGroup
		readerWG.Add(wantErrors)
		var readerMu sync.Mutex
		var received []error
		go func() {
			for i := 0; i < wantErrors; i++ {
				e := <-errs // a parked reader makes the non-blocking report send succeed
				readerMu.Lock()
				received = append(received, e)
				readerMu.Unlock()
				readerWG.Done()
			}
		}()

		in := make(chan int, len(input))
		ds := datastreams.New[int](context.Background(), in, errs)
		for _, v := range input {
			in <- v
		}
		close(in)

		done := runSinkAsync(t, sinker, context.Background(), ds)
		waitSinkDone(t, done, "shutdown with reading unbuffered error channel")

		readerDone := make(chan struct{})
		go func() { readerWG.Wait(); close(readerDone) }()
		select {
		case <-readerDone:
		case <-time.After(30 * time.Second):
			t.Fatal("error reader did not collect the expected errors")
		}
		readerMu.Lock()
		require.Len(t, received, wantErrors, "the live reader must receive every error")
		for _, e := range received {
			assert.ErrorIs(t, e, errShutdownBatch)
		}
		readerMu.Unlock()
		require.Len(t, sinker.Errors(), wantErrors)
	})

	t.Run("small buffered channel overflow keeps failures observable", func(t *testing.T) {
		const batchSize = 2
		input := []int{1, 2, 3, 4, 5} // 3 failures but channel capacity 1

		rec := &batchRecorder{failEvery: true}
		errs := make(chan error, 1)
		sinker := NewBatchSinker(rec.flush, batchSize, errs)

		in := make(chan int, len(input))
		ds := datastreams.New[int](context.Background(), in, errs)
		for _, v := range input {
			in <- v
		}
		close(in)

		done := runSinkAsync(t, sinker, context.Background(), ds)
		waitSinkDone(t, done, "shutdown with overflowing buffered error channel")

		require.Len(t, sinker.Errors(), 3, "overflow errors must be retained, not dropped")
		// One error sits in the buffer; the relay parks on the rest until the
		// caller drains the channel after shutdown.
		forwarded := drainErrorChannel(t, errs, 3)
		for _, err := range forwarded {
			assert.ErrorIs(t, err, errShutdownBatch)
		}
	})

	t.Run("failing synchronous tail flush with unbuffered channel returns", func(t *testing.T) {
		// This is the exact regression from the reported bug: the final
		// synchronous tail flush used to block forever on `errs <- err`.
		const batchSize = 4
		input := []int{1, 2, 3, 4, 5} // full batch succeeds, tail {5} fails

		var flushMu sync.Mutex
		var batches [][]int
		flush := func(_ context.Context, batch []int) error {
			cp := append([]int(nil), batch...)
			flushMu.Lock()
			batches = append(batches, cp)
			flushMu.Unlock()
			if len(batch) == 1 && batch[0] == 5 {
				return errShutdownBatch
			}
			return nil
		}

		errs := make(chan error) // unbuffered, no reader
		sinker := NewBatchSinker(flush, batchSize, errs)

		in := make(chan int, len(input))
		ds := datastreams.New[int](context.Background(), in, errs)
		for _, v := range input {
			in <- v
		}
		close(in)

		done := runSinkAsync(t, sinker, context.Background(), ds)
		waitSinkDone(t, done, "synchronous failing tail flush must not block")

		observed := sinker.Errors()
		require.Len(t, observed, 1)
		assert.ErrorIs(t, observed[0], errShutdownBatch)
		flushMu.Lock()
		assert.ElementsMatch(t, [][]int{{1, 2, 3, 4}, {5}}, batches)
		flushMu.Unlock()

		forwarded := drainErrorChannel(t, errs, 1)
		assert.ErrorIs(t, forwarded[0], errShutdownBatch)
	})

	t.Run("failing cancel tail with unbuffered channel returns", func(t *testing.T) {
		const batchSize = 4
		input := []int{1, 2, 3} // everything is the cancel-time tail

		flush := func(_ context.Context, batch []int) error {
			if len(batch) == len(input) {
				return errShutdownBatch
			}
			return nil
		}
		errs := make(chan error)
		sinker := NewBatchSinker(flush, batchSize, errs)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		in := make(chan int, len(input))
		ds := datastreams.New[int](ctx, in, errs)
		done := runSinkAsync(t, sinker, ctx, ds)
		for _, v := range input {
			in <- v
		}
		assertEventually(t, func() bool { return sinker.Len() == len(input) }, "tail accumulated")
		cancel()
		waitSinkDone(t, done, "failing cancel tail must not block")
		require.Len(t, sinker.Errors(), 1)
		assert.ErrorIs(t, sinker.Errors()[0], errShutdownBatch)

		forwarded := drainErrorChannel(t, errs, 1)
		assert.ErrorIs(t, forwarded[0], errShutdownBatch)
	})
}

// TestBatchSinker_NormalBatchBoundariesAndOrder covers acceptance A7:
// with no cancellation and an exact multiple of batchSize, batches are
// triggered at batch size with the established contiguous partitioning.
func TestBatchSinker_NormalBatchBoundariesAndOrder(t *testing.T) {
	const batchSize = 3
	input := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12} // exactly 4 batches

	rec := &batchRecorder{}
	errs := make(chan error, 16)
	sinker := NewBatchSinker(rec.flush, batchSize, errs)

	in := make(chan int, len(input))
	ds := datastreams.New[int](context.Background(), in, errs)
	go func() {
		for _, v := range input {
			in <- v
		}
		close(in)
	}()

	require.NoError(t, sinker.Sink(context.Background(), ds))

	want := [][]int{{1, 2, 3}, {4, 5, 6}, {7, 8, 9}, {10, 11, 12}}
	got := rec.snapshot()
	require.Len(t, got, len(want), "exactly batchSize-sized batches only")
	for _, batch := range got {
		assert.Len(t, batch, batchSize, "normal-path batches must be full size")
	}
	assert.ElementsMatch(t, want, got, "batch partition and intra-batch order must match convention")
	assert.Equal(t, input, flattenBatches(want), "expected partition covers input in order")
	assert.Empty(t, sinker.Errors())
}

// TestBatchSinker_FullBatchesAreIndependentBackingArrays guards against the
// batch-alias race where an in-flight asynchronous batch shares its backing
// array with the accumulator and later items overwrite delivered elements.
func TestBatchSinker_FullBatchesAreIndependentBackingArrays(t *testing.T) {
	const batchSize = 2

	gate := make(chan struct{})
	var entered atomic.Int64
	var mu sync.Mutex
	var recorded [][]int

	flush := func(_ context.Context, batch []int) error {
		entered.Add(1)
		<-gate // hold the batch open while later batches are accumulated
		cp := append([]int(nil), batch...)
		mu.Lock()
		recorded = append(recorded, cp)
		mu.Unlock()
		return nil
	}

	errs := make(chan error, 8)
	sinker := NewBatchSinker(flush, batchSize, errs)
	in := make(chan int, 16)
	ds := datastreams.New[int](context.Background(), in, errs)
	done := runSinkAsync(t, sinker, context.Background(), ds)

	in <- 1
	in <- 2 // full batch A: {1,2}, flush blocks on gate
	assertEventually(t, func() bool { return entered.Load() == 1 }, "batch A flush entered")

	in <- 3
	in <- 4 // full batch B: {3,4}
	assertEventually(t, func() bool { return entered.Load() == 2 }, "batch B flush entered")

	in <- 5 // pending tail {5}
	close(in)

	// Release the blocked full-batch flushes; the channel-close shutdown is
	// waiting on their WaitGroup.
	close(gate)
	waitSinkDone(t, done, "independent-batch shutdown")

	mu.Lock()
	got := append([][]int(nil), recorded...)
	mu.Unlock()

	assert.ElementsMatch(t, [][]int{{1, 2}, {3, 4}, {5}}, got,
		"in-flight batches must retain their own elements despite later appends")
}

// TestBatchSinker_EmptyAndImmediateCancel covers empty inputs and
// cancellation before any data arrives.
func TestBatchSinker_EmptyAndImmediateCancel(t *testing.T) {
	t.Run("closed empty channel delivers nothing", func(t *testing.T) {
		rec := &batchRecorder{}
		errs := make(chan error, 4)
		sinker := NewBatchSinker(rec.flush, 4, errs)
		in := make(chan int)
		close(in)
		ds := datastreams.New[int](context.Background(), in, errs)
		require.NoError(t, sinker.Sink(context.Background(), ds))
		assert.Equal(t, 0, rec.recordedCount())
		assert.Empty(t, sinker.Errors())
	})

	t.Run("cancel before data delivers nothing", func(t *testing.T) {
		rec := &batchRecorder{}
		errs := make(chan error, 4)
		sinker := NewBatchSinker(rec.flush, 4, errs)
		ctx, cancel := context.WithCancel(context.Background())
		in := make(chan int) // open, no producer
		ds := datastreams.New[int](ctx, in, errs)
		done := runSinkAsync(t, sinker, ctx, ds)
		cancel()
		waitSinkDone(t, done, "immediate cancel")
		assert.Equal(t, 0, rec.recordedCount())
		assert.Empty(t, sinker.Errors())
	})
}

// TestBatchSinker_DrainErrorsClearsRetainedFailures verifies the explicit
// drain accessor semantics.
func TestBatchSinker_DrainErrorsClearsRetainedFailures(t *testing.T) {
	rec := &batchRecorder{failEvery: true}
	errs := make(chan error) // unbuffered, no reader -> all retained
	sinker := NewBatchSinker(rec.flush, 1, errs)

	in := make(chan int, 3)
	ds := datastreams.New[int](context.Background(), in, errs)
	for _, v := range []int{1, 2, 3} {
		in <- v
	}
	close(in)
	require.NoError(t, sinker.Sink(context.Background(), ds))

	first := sinker.DrainErrors()
	require.Len(t, first, 3)
	assert.Len(t, sinker.Errors(), 0, "DrainErrors must clear the retained list")
	second := sinker.DrainErrors()
	assert.Empty(t, second)
}
