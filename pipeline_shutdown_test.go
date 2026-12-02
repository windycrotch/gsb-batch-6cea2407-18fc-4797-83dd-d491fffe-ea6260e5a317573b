package pipelines

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
	"github.com/elastiflow/pipelines/datastreams/sinks"
	"github.com/elastiflow/pipelines/datastreams/sources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errShutdownPipelineFlush is the sentinel failure used by pipeline-level
// shutdown tests.
var errShutdownPipelineFlush = errors.New("simulated pipeline batch flush failure")

// shutdownBatchRecorder is a thread-safe onFlush recorder for pipeline tests.
type shutdownBatchRecorder struct {
	mu        sync.Mutex
	batches   [][]int
	calls     atomic.Int64
	failEvery bool
}

func (r *shutdownBatchRecorder) flush(_ context.Context, batch []int) error {
	r.calls.Add(1)
	cp := append([]int(nil), batch...)
	r.mu.Lock()
	r.batches = append(r.batches, cp)
	r.mu.Unlock()
	if r.failEvery {
		return errShutdownPipelineFlush
	}
	return nil
}

func (r *shutdownBatchRecorder) snapshot() [][]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]int, len(r.batches))
	for i, b := range r.batches {
		out[i] = append([]int(nil), b...)
	}
	return out
}

// assertReturnsWithin runs fn in a goroutine and fails the test if it does
// not return within timeout. It is the deadlock guard for shutdown calls.
func assertReturnsWithin(t *testing.T, fn func(), timeout time.Duration, what string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("%s did not return within %s", what, timeout)
	}
}

func assertChannelClosedEventually(t *testing.T, ch <-chan int, what string) {
	t.Helper()
	require.Eventually(t, func() bool {
		select {
		case _, ok := <-ch:
			return !ok
		default:
			return false
		}
	}, 15*time.Second, 10*time.Millisecond, what)
}

func identityIntStage() StreamFunc[int, int] {
	return func(ds datastreams.DataStream[int]) datastreams.DataStream[int] {
		return ds.Run(func(v int) (int, error) { return v, nil })
	}
}

// TestPipeline_CloseIsAwaitableAndRepeatedCloseSafe covers acceptance A4/A5
// for a single pipeline without a Sink: Close cancels and waits for stage
// goroutines, Out closes, and repeated/concurrent Close and Wait are safe.
func TestPipeline_CloseIsAwaitableAndRepeatedCloseSafe(t *testing.T) {
	in := make(chan int) // open, no producer: the source adapter stays blocked but is untracked
	errs := make(chan error, 8)
	p := New[int, int](context.Background(), sources.FromChannel(in), errs).Start(
		func(ds datastreams.DataStream[int]) datastreams.DataStream[int] {
			return ds.Run(func(v int) (int, error) { return v * 2, nil })
		},
	)

	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		for range p.Out() { //nolint:revive // drain until closed
		}
	}()

	// First Close is the awaitable shutdown boundary.
	assertReturnsWithin(t, func() { p.Close() }, 15*time.Second, "first Pipeline.Close")

	// Repeated sequential Close/Wait must be no-ops that return promptly.
	p.Close()
	p.Close()
	assertReturnsWithin(t, func() { p.Wait() }, 5*time.Second, "Pipeline.Wait after Close")
	p.Wait()

	// Concurrent Close calls from many goroutines must not panic or deadlock.
	var closeWG sync.WaitGroup
	for i := 0; i < 8; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			p.Close()
		}()
	}
	closeDone := make(chan struct{})
	go func() { closeWG.Wait(); close(closeDone) }()
	select {
	case <-closeDone:
	case <-time.After(15 * time.Second):
		t.Fatal("concurrent repeated Pipeline.Close deadlocked")
	}

	assertChannelClosedEventually(t, p.Out(), "pipeline Out channel closed after Close")
	drainWG.Wait()

	// After shutdown the error channel read must not block (no errors sent).
	select {
	case e := <-errs:
		t.Fatalf("unexpected error after shutdown: %v", e)
	default:
	}
}

// TestPipelines_CloseRepeatedAndWaitSafe covers acceptance A5 for a collection.
func TestPipelines_CloseRepeatedAndWaitSafe(t *testing.T) {
	errs := make(chan error, 32)
	root := New[int, int](context.Background(), NewMockSource([]int{1, 2, 3, 4}), errs)
	coll := root.Copy(3).Start(identityIntStage())
	require.Len(t, coll, 3)

	var drainWG sync.WaitGroup
	for _, p := range coll {
		drainWG.Add(1)
		go func(p *Pipeline[int, int]) {
			defer drainWG.Done()
			for range p.Out() { //nolint:revive
			}
		}(p)
	}

	assertReturnsWithin(t, func() { coll.Close() }, 15*time.Second, "Pipelines.Close")
	coll.Close() // repeated
	coll.Close() // repeated

	assertReturnsWithin(t, func() { coll.Wait() }, 5*time.Second, "Pipelines.Wait after Close")
	coll.Wait()

	for i, p := range coll {
		assertChannelClosedEventually(t, p.Out(), fmt.Sprintf("pipeline %d Out closed", i))
	}
	drainWG.Wait()
}

// TestPipeline_BatchSinker_CancelShutdownDeliversTailExactlyOnce covers the
// integrated cancel path (A2/A4): the pipeline is closed while a half batch is
// pending in the BatchSinker; Close waits for the sink's final flush.
func TestPipeline_BatchSinker_CancelShutdownDeliversTailExactlyOnce(t *testing.T) {
	const batchSize = 4
	input := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10} // 2 full batches + tail of 2

	rec := &shutdownBatchRecorder{}
	errs := make(chan error, 32)
	in := make(chan int, len(input))
	p := New[int, int](
		context.Background(),
		sources.FromChannel(in, sources.Params{BufferSize: 32}),
		errs,
	).Start(func(ds datastreams.DataStream[int]) datastreams.DataStream[int] {
		return ds.Run(func(v int) (int, error) { return v, nil }, datastreams.Params{BufferSize: 32})
	})
	bs := sinks.NewBatchSinker(rec.flush, batchSize, errs)

	sinkReturned := make(chan error, 1)
	go func() { sinkReturned <- p.Sink(bs) }()

	for _, v := range input {
		in <- v
	}
	require.Eventually(t, func() bool {
		return rec.calls.Load() == 2 && bs.Len() == 2
	}, 15*time.Second, 5*time.Millisecond,
		"pipeline did not reach two full batches plus a pending tail")

	// Close must be the single awaitable boundary: cancel stages, wait for
	// stage exit, and wait for the BatchSinker's exactly-once tail flush.
	assertReturnsWithin(t, func() { p.Close() }, 30*time.Second, "pipeline Close with BatchSinker")

	select {
	case err := <-sinkReturned:
		assert.NoError(t, err)
	case <-time.After(15 * time.Second):
		t.Fatal("Pipeline.Sink did not return after Close")
	}

	want := [][]int{{1, 2, 3, 4}, {5, 6, 7, 8}, {9, 10}}
	got := rec.snapshot()
	require.Len(t, got, 3)
	assert.ElementsMatch(t, want, got)
	var flat []int
	for _, b := range got {
		flat = append(flat, b...)
	}
	assert.ElementsMatch(t, input, flat, "cancel shutdown must deliver every element once")
	assert.Equal(t, 0, bs.Len())
	assert.Empty(t, bs.Errors())

	// Close/Wait after the sink finished remain safe.
	p.Close()
	p.Wait()
}

// TestPipeline_BatchSinker_ChannelCloseDelivery covers acceptance A1 through
// the full pipeline: close the upstream channel after two batches plus a half
// batch and let the chain drain naturally into the terminal tail flush.
func TestPipeline_BatchSinker_ChannelCloseDelivery(t *testing.T) {
	const batchSize = 4
	input := []int{1, 2, 3, 4, 5, 6, 7, 8, 9} // 2 full + tail 1

	rec := &shutdownBatchRecorder{}
	errs := make(chan error, 32)
	in := make(chan int, len(input))
	p := New[int, int](
		context.Background(),
		sources.FromChannel(in, sources.Params{BufferSize: 32}),
		errs,
	).Start(func(ds datastreams.DataStream[int]) datastreams.DataStream[int] {
		return ds.Run(func(v int) (int, error) { return v, nil }, datastreams.Params{BufferSize: 32})
	})
	bs := sinks.NewBatchSinker(rec.flush, batchSize, errs)

	go func() {
		for _, v := range input {
			in <- v
		}
		close(in)
	}()

	require.NoError(t, p.Sink(bs))

	// Natural completion; closing afterwards (repeatedly) must be safe.
	p.Close()
	p.Close()

	want := [][]int{{1, 2, 3, 4}, {5, 6, 7, 8}, {9}}
	got := rec.snapshot()
	require.Len(t, got, 3)
	assert.ElementsMatch(t, want, got)
	assert.ElementsMatch(t, input, flattenShutdownBatches(got))
	assert.Empty(t, bs.Errors())
}

// TestPipeline_BatchSinker_ErrorChannelFullCloseReturns covers acceptance A3
// at the pipeline boundary: an unbuffered shared error channel with no reader
// and failing flushes must not stall Close/Wait, and failures stay observable
// on the sinker after shutdown.
func TestPipeline_BatchSinker_ErrorChannelFullCloseReturns(t *testing.T) {
	const batchSize = 2
	input := []int{1, 2, 3, 4, 5} // 3 failing batches

	rec := &shutdownBatchRecorder{failEvery: true}
	errs := make(chan error) // unbuffered, no reader
	in := make(chan int, len(input))
	p := New[int, int](
		context.Background(),
		sources.FromChannel(in, sources.Params{BufferSize: 16}),
		errs,
	).Start(identityIntStage())
	bs := sinks.NewBatchSinker(rec.flush, batchSize, errs)

	sinkDone := make(chan struct{})
	go func() {
		_ = p.Sink(bs)
		close(sinkDone)
	}()

	for _, v := range input {
		in <- v
	}
	require.Eventually(t, func() bool { return len(bs.Errors()) >= 2 },
		15*time.Second, 5*time.Millisecond, "two full-batch failures must be recorded before close")

	assertReturnsWithin(t, func() { p.Close() }, 30*time.Second, "Close with an unread unbuffered error channel")

	select {
	case <-sinkDone:
	case <-time.After(15 * time.Second):
		t.Fatal("Pipeline.Sink remained stuck after Close")
	}

	observed := bs.Errors()
	require.Len(t, observed, 3, "the two full batches plus the cancel tail all failed and must be observable")
	for _, err := range observed {
		assert.ErrorIs(t, err, errShutdownPipelineFlush)
	}
}

// TestPipelines_ConcurrentClose_SharedErrorChannel covers acceptance A6 and
// hazard H3/I2: several independent Pipelines collections share one
// unbuffered error channel; all collections are Closed and Waited concurrently
// while every BatchSinker flush fails. No collection may block another and no
// failure may be lost.
func TestPipelines_ConcurrentClose_SharedErrorChannel(t *testing.T) {
	const collections = 4
	const pipesPerCollection = 3
	const batchSize = 2
	const itemsPerPipe = 5 // 2 full batches + 1 tail = 3 flushes per sink

	errs := make(chan error) // shared, unbuffered, intentionally no reader

	type pipeSetup struct {
		p  *Pipeline[int, int]
		bs *sinks.BatchSinker[int]
	}
	var allColls []Pipelines[int, int]
	var allSetups []pipeSetup
	var sinkWG sync.WaitGroup

	for c := 0; c < collections; c++ {
		coll := make(Pipelines[int, int], 0, pipesPerCollection)
		for i := 0; i < pipesPerCollection; i++ {
			rec := &shutdownBatchRecorder{failEvery: true}
			in := make(chan int, itemsPerPipe)
			p := New[int, int](
				context.Background(),
				sources.FromChannel(in, sources.Params{BufferSize: 16}),
				errs,
			).Start(identityIntStage())
			bs := sinks.NewBatchSinker(rec.flush, batchSize, errs)

			allSetups = append(allSetups, pipeSetup{p: p, bs: bs})
			coll = append(coll, p)

			sinkWG.Add(1)
			go func(p *Pipeline[int, int], bs *sinks.BatchSinker[int]) {
				defer sinkWG.Done()
				_ = p.Sink(bs)
			}(p, bs)

			for v := 1; v <= itemsPerPipe; v++ {
				in <- v
			}
		}
		allColls = append(allColls, coll)
	}

	// Each sink must have dispatched its two full failing batches before the
	// concurrent shutdown begins (this also proves all sink goroutines ran).
	require.Eventually(t, func() bool {
		for _, setup := range allSetups {
			if len(setup.bs.Errors()) < 2 {
				return false
			}
		}
		return true
	}, 30*time.Second, 10*time.Millisecond, "sinks did not reach their full-batch failures")

	// Concurrently Close and Wait every collection.
	var shutdownWG sync.WaitGroup
	shutdownWG.Add(len(allColls) * 2)
	for _, coll := range allColls {
		coll := coll
		go func() {
			defer shutdownWG.Done()
			coll.Close()
		}()
		go func() {
			defer shutdownWG.Done()
			coll.Wait()
		}()
	}
	shutdownDone := make(chan struct{})
	go func() {
		shutdownWG.Wait()
		close(shutdownDone)
	}()
	select {
	case <-shutdownDone:
	case <-time.After(30 * time.Second):
		t.Fatal("concurrent Close/Wait of multiple collections deadlocked")
	}

	// Every Sink goroutine must have returned.
	sinkDone := make(chan struct{})
	go func() { sinkWG.Wait(); close(sinkDone) }()
	select {
	case <-sinkDone:
	case <-time.After(30 * time.Second):
		t.Fatal("some BatchSinker Sink goroutines did not finish")
	}

	// Each sink observed exactly its three failing batches; the shared error
	// channel never blocked any of them and no failure was swallowed.
	require.Len(t, allSetups, collections*pipesPerCollection)
	for i, setup := range allSetups {
		observed := setup.bs.Errors()
		assert.Len(t, observed, 3, "sink %d should observe 3 flush errors", i)
		for _, err := range observed {
			assert.ErrorIs(t, err, errShutdownPipelineFlush)
		}
	}
}

// flattenShutdownBatches concatenates recorded batches for coverage checks.
func flattenShutdownBatches(batches [][]int) []int {
	var out []int
	for _, b := range batches {
		out = append(out, b...)
	}
	return out
}
