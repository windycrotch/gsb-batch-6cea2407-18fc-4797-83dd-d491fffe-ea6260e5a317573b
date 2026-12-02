// Package hybrid implements the "backfill history first, then seamlessly move
// to realtime" execution model used by Apollo queries.
//
// The orchestration core is deliberately independent of the DSL, the chain
// client and the output sinks: it drives a Source (block ranges + live
// subscriptions) and a Committer (transform/filter/save + persistence) through
// a small, testable state machine. The concrete EVM wiring lives in the
// chainservice package.
//
// Correctness properties guaranteed by the state machine:
//
//   - Historical backfill is split into fixed block shards. Each shard is
//     retried independently with exponential backoff; completed shards advance
//     a checkpoint cursor, so a failed shard is never replayed from the
//     beginning of the query.
//   - Before switching to live, subscriptions are opened first and a bridge
//     range up to a fresh chain head is fetched afterwards. The overlap is
//     resolved with a per-query record key set, so no event is missed and no
//     event is committed twice.
//   - A broken subscription triggers a bounded number of reconnect rounds.
//     Every round catches up from the last confirmed block (inclusive) in
//     shards and then re-subscribes. Exhausting the budget returns
//     ErrMaxReconnectsExceeded so the process can exit non-zero while all
//     already-written rows remain on disk / in the database.
//   - Cancellation (SIGINT/SIGTERM or a sibling query's fatal failure) stops
//     new requests; a commit already in progress runs to completion because
//     the Committer is invoked synchronously.
package hybrid

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/chainbound/apollo/log"
	"github.com/rs/zerolog"
)

var (
	// ErrMaxShardRetries is returned when a backfill shard could not be
	// completed after its retry budget was exhausted.
	ErrMaxShardRetries = errors.New("hybrid: backfill shard failed after retries")
	// ErrMaxReconnectsExceeded is returned when the live stream could not be
	// restored within the configured reconnect budget.
	ErrMaxReconnectsExceeded = errors.New("hybrid: live subscription reconnect budget exhausted")
)

// Options tunes a QueryRunner. Zero values are replaced by DefaultOptions.
type Options struct {
	// ShardBlocks is the maximum inclusive block span of one backfill shard.
	ShardBlocks uint64
	// MaxShardRetries is the number of extra attempts after the first attempt
	// for a failed shard.
	MaxShardRetries int
	// ShardRetryBackoff is the base delay between shard retries; each
	// subsequent attempt doubles it (capped).
	ShardRetryBackoff time.Duration
	// MaxReconnects is the number of reconnect/catch-up rounds allowed after
	// the initial live subscription fails or drops.
	MaxReconnects int
	// ReconnectBackoff is the base delay between reconnect rounds.
	ReconnectBackoff time.Duration
	// DedupSize is the LRU capacity of the per-query record key set.
	DedupSize int
}

// DefaultOptions returns the production-ready tuning defaults.
func DefaultOptions() Options {
	return Options{
		ShardBlocks:       1000,
		MaxShardRetries:   3,
		ShardRetryBackoff: 500 * time.Millisecond,
		MaxReconnects:     5,
		ReconnectBackoff:  1 * time.Second,
		DedupSize:         1 << 16,
	}
}

// WithDefaults returns o with zero fields filled from DefaultOptions.
func (o Options) WithDefaults() Options {
	d := DefaultOptions()
	if o.ShardBlocks == 0 {
		o.ShardBlocks = d.ShardBlocks
	}
	if o.MaxShardRetries < 0 {
		o.MaxShardRetries = d.MaxShardRetries
	}
	if o.ShardRetryBackoff == 0 {
		o.ShardRetryBackoff = d.ShardRetryBackoff
	}
	if o.MaxReconnects < 0 {
		o.MaxReconnects = d.MaxReconnects
	}
	if o.ReconnectBackoff == 0 {
		o.ReconnectBackoff = d.ReconnectBackoff
	}
	if o.DedupSize == 0 {
		o.DedupSize = d.DedupSize
	}
	return o
}

// Target identifies one independent event stream of a query (one contract
// event or one global event). IDs must be stable across reconnects.
type Target struct {
	ID string
}

// Record is one deduplicatable chain event. Value is opaque to this package;
// the Apollo adapter stores a *github.com/chainbound/apollo/types.CallResult.
type Record struct {
	// Key is the globally stable identity of the source log
	// (block hash + log index in the Apollo adapter).
	Key string
	// Block is the block number the record belongs to.
	Block uint64
	// Value is the processed payload (adapter-specific).
	Value any
	// Err carries a per-record processing error. A record with Err set is
	// logged and skipped; fetch-level failures are reported by Source calls.
	Err error
}

// Subscription is a live stream of records for one Target.
type Subscription interface {
	// Records delivers processed records until the subscription ends or is
	// closed. The channel is closed when the stream terminates.
	Records() <-chan Record
	// Err delivers the transport/stream error that caused the subscription to
	// fail. It receives at most one value.
	Err() <-chan error
	// Close tears down the subscription and releases its resources.
	Close() error
}

// Source is the chain-facing side of one query. It is implemented by the
// chainservice adapter and may be faked in tests.
type Source interface {
	// Targets returns the event streams that make up the query.
	Targets() []Target
	// Head returns the latest mined block number on the query's chain.
	Head(ctx context.Context, target Target) (uint64, error)
	// Backfill fetches and processes all events of target in the inclusive
	// block range [from, to]. Returning an error means the shard may be
	// retried as a whole; no checkpoint is advanced.
	Backfill(ctx context.Context, target Target, from, to uint64) ([]Record, error)
	// Subscribe opens a live subscription for target. fromBlock is a hint used
	// by polling fallbacks; push subscriptions ignore it because the caller
	// bridges the gap and deduplicates overlaps.
	Subscribe(ctx context.Context, target Target, fromBlock uint64) (Subscription, error)
}

// Committer persists one processed record through evaluation and output.
// A QueryRunner invokes it serially, so implementations only need to be safe
// for concurrent use across different queries.
type Committer interface {
	Commit(ctx context.Context, rec Record) error
}

// QueryRunner runs the hybrid backfill→live state machine for one query.
type QueryRunner struct {
	Name       string
	StartBlock uint64
	// EndBlock is the configured historical end. Zero means "up to the
	// current chain head" at run start. Values above the head are clamped.
	EndBlock uint64

	Opts       Options
	Source     Source
	Committer  Committer
	Checkpoint CheckpointStore // optional; nil disables persistence

	log zerolog.Logger

	keys *KeySet

	// progressMu protects commitMax and rangeCovered.
	progressMu   sync.Mutex
	commitMax    uint64
	rangeCovered uint64
}

// NewQueryRunner constructs a runner.
func NewQueryRunner(name string, start, end uint64, src Source, cm Committer, opts Options, cps CheckpointStore) *QueryRunner {
	return &QueryRunner{
		Name:       name,
		StartBlock: start,
		EndBlock:   end,
		Opts:       opts.WithDefaults(),
		Source:     src,
		Committer:  cm,
		Checkpoint: cps,
		log:        log.NewLogger("hybrid").With().Str("query", name).Logger(),
		keys:       NewKeySet(opts.DedupSize),
	}
}

// Run executes the full hybrid lifecycle until the context is canceled or a
// fatal budget is exhausted.
func (r *QueryRunner) Run(ctx context.Context) error {
	if len(r.Source.Targets()) == 0 {
		return fmt.Errorf("query %s: no event targets", r.Name)
	}

	cursor := r.StartBlock

	// Resume from a persisted shard checkpoint when it matches this run's
	// shard geometry.
	if r.Checkpoint != nil {
		cp, err := r.Checkpoint.Load(ctx, r.Name)
		switch {
		case err == nil && cp != nil:
			if cp.ShardBlocks == r.Opts.ShardBlocks && cp.NextBlock > r.StartBlock {
				cursor = cp.NextBlock
				r.log.Info().Uint64("next_block", cursor).Msg("resuming backfill from checkpoint")
				r.setRangeCovered(cursor - 1)
			} else {
				r.log.Debug().Msg("checkpoint geometry mismatch, restarting backfill from start")
			}
		case errors.Is(err, ErrNoCheckpoint):
			// fresh run
		default:
			r.log.Warn().Err(err).Msg("could not load checkpoint, starting from configured start")
		}
	}

	// ---- Phase 1: historical shard backfill -------------------------------
	first := r.Source.Targets()[0]
	head, err := r.Source.Head(ctx, first)
	if err != nil {
		return fmt.Errorf("query %s: getting chain head: %w", r.Name, err)
	}

	backfillEnd := r.EndBlock
	if backfillEnd == 0 || backfillEnd > head {
		backfillEnd = head
	}

	if cursor <= backfillEnd {
		r.log.Info().
			Uint64("from", cursor).Uint64("to", backfillEnd).
			Uint64("shard_blocks", r.Opts.ShardBlocks).
			Msg("starting historical backfill")

		if err := r.backfillRange(ctx, cursor, backfillEnd); err != nil {
			return err
		}
		cursor = backfillEnd + 1
		if err := r.saveCheckpoint(ctx, cursor); err != nil {
			r.log.Warn().Err(err).Msg("could not persist checkpoint")
		}
	} else {
		r.log.Info().Uint64("cursor", cursor).Uint64("head", head).Msg("checkpoint already past historical range")
	}

	// ---- Phase 2: seamless switch to live with reconnect loop --------------
	return r.runLive(ctx, cursor)
}

// backfillRange processes [from, to] in shards. Each shard is retried
// independently and the checkpoint cursor advances only after the whole shard
// (all targets and all their records) has been committed.
func (r *QueryRunner) backfillRange(ctx context.Context, from, to uint64) error {
	if from > to {
		return nil
	}

	for start := from; start <= to; {
		end := start + r.Opts.ShardBlocks - 1
		if end < start || end > to { // overflow guard / clamp
			end = to
		}

		if err := r.runShardAllTargets(ctx, start, end); err != nil {
			return err
		}

		r.setRangeCovered(end)
		if err := r.saveCheckpoint(ctx, end+1); err != nil {
			r.log.Warn().Err(err).Uint64("next_block", end+1).Msg("could not persist shard checkpoint")
		}
		r.log.Debug().Uint64("shard_from", start).Uint64("shard_to", end).Msg("shard committed")

		if end == to {
			break
		}
		start = end + 1
	}
	return nil
}

func (r *QueryRunner) runShardAllTargets(ctx context.Context, from, to uint64) error {
	for _, t := range r.Source.Targets() {
		if err := r.runShard(ctx, t, from, to); err != nil {
			return err
		}
	}
	return nil
}

// runShard fetches and commits one target's shard with bounded retries.
func (r *QueryRunner) runShard(ctx context.Context, t Target, from, to uint64) error {
	attempts := r.Opts.MaxShardRetries + 1
	var lastErr error

	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		records, err := r.Source.Backfill(ctx, t, from, to)
		if err == nil {
			commitFailed := false
			for _, rec := range records {
				if err := r.accept(ctx, rec); err != nil {
					lastErr = fmt.Errorf("committing record block %d: %w", rec.Block, err)
					commitFailed = true
					break
				}
			}
			if !commitFailed {
				return nil
			}
		} else {
			lastErr = fmt.Errorf("fetching shard [%d,%d] for %s: %w", from, to, t.ID, err)
		}

		r.log.Warn().
			Str("target", t.ID).Uint64("from", from).Uint64("to", to).
			Int("attempt", attempt+1).Int("max_attempts", attempts).
			Err(lastErr).Msg("shard failed, retrying")

		if attempt < attempts-1 {
			if !waitBackoff(ctx, r.Opts.ShardRetryBackoff, attempt) {
				return ctx.Err()
			}
		}
	}

	return fmt.Errorf("%w: target %s shard [%d,%d]: %v", ErrMaxShardRetries, t.ID, from, to, lastErr)
}

// runLive owns the subscription switch and the reconnect/catch-up loop.
//
// Invariant per round: subscriptions are established before the bridge range
// is fetched; the bridge covers up to a fresh head; records from both sources
// pass through the same key dedup. On subscription failure the next round
// catches up from the last confirmed block (inclusive).
func (r *QueryRunner) runLive(ctx context.Context, fromBlock uint64) error {
	round := 0

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		subs, err := r.subscribeAll(ctx, fromBlock)
		if err != nil {
			if !r.reconnectBudgetLeft(round) {
				return fmt.Errorf("%w: subscribing: %v", ErrMaxReconnectsExceeded, err)
			}
			r.log.Warn().Err(err).Int("reconnect_round", round+1).Msg("subscription setup failed, will catch up and retry")
			round++
			if !waitBackoff(ctx, r.Opts.ReconnectBackoff, round-1) {
				return ctx.Err()
			}
			fromBlock = r.lastConfirmedBlock()
			continue
		}

		// Bridge gap between the backfill watermark and the fresh head while
		// the subscriptions are already running.
		head, headErr := r.Source.Head(ctx, r.Source.Targets()[0])
		if headErr == nil && fromBlock <= head {
			if bfErr := r.backfillRange(ctx, fromBlock, head); bfErr != nil {
				r.closeSubs(subs)
				return bfErr
			}
			fromBlock = head + 1
			_ = r.saveCheckpoint(ctx, fromBlock)
		} else if headErr != nil {
			r.log.Warn().Err(headErr).Msg("could not read head during switch bridge; subscription stream will be used")
		}

		pumpErr := r.pump(ctx, subs)
		r.closeSubs(subs)

		if err := ctx.Err(); err != nil {
			// Graceful shutdown (signal or sibling fatal): in-flight commits
			// are synchronous and have already completed.
			return err
		}

		// The live stream broke. Catch up from the last confirmed block and
		// re-subscribe, unless the reconnect budget is exhausted.
		confirmed := r.lastConfirmedBlock()
		if confirmed < r.StartBlock {
			confirmed = r.StartBlock
		}

		r.log.Warn().
			Err(pumpErr).Uint64("confirmed_block", confirmed).
			Int("reconnect_round", round+1).
			Int("max_reconnects", r.Opts.MaxReconnects).
			Msg("live subscription interrupted; catching up from last confirmed block")

		if !r.reconnectBudgetLeft(round) {
			return fmt.Errorf("%w: last stream error: %v", ErrMaxReconnectsExceeded, pumpErr)
		}

		round++
		fromBlock = confirmed
		if !waitBackoff(ctx, r.Opts.ReconnectBackoff, round-1) {
			return ctx.Err()
		}
	}
}

func (r *QueryRunner) reconnectBudgetLeft(round int) bool {
	// round is the number of failed rounds already consumed. The initial
	// subscription attempt is free; each failure consumes one reconnect.
	return round < r.Opts.MaxReconnects
}

func (r *QueryRunner) subscribeAll(ctx context.Context, fromBlock uint64) ([]Subscription, error) {
	subs := make([]Subscription, 0, len(r.Source.Targets()))
	for _, t := range r.Source.Targets() {
		sub, err := r.Source.Subscribe(ctx, t, fromBlock)
		if err != nil {
			r.closeSubs(subs)
			return nil, fmt.Errorf("target %s: %w", t.ID, err)
		}
		subs = append(subs, sub)
	}
	return subs, nil
}

func (r *QueryRunner) closeSubs(subs []Subscription) {
	for _, sub := range subs {
		if sub != nil {
			_ = sub.Close()
		}
	}
}

// pump merges all subscription streams and commits records serially. It
// returns when any subscription reports an error, all streams end, or the
// context is canceled.
func (r *QueryRunner) pump(ctx context.Context, subs []Subscription) error {
	records := fanInRecords(ctx, subs)

	errCh := make(chan error, len(subs))
	for _, sub := range subs {
		go func(s Subscription) {
			select {
			case err, ok := <-s.Err():
				if ok && err != nil {
					errCh <- err
					return
				}
				errCh <- nil
			case <-ctx.Done():
				errCh <- ctx.Err()
			}
		}(sub)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errCh:
			if err != nil {
				return err
			}
			// A nil error means one stream ended cleanly; keep pumping the
			// others. The records channel closes once all streams are gone.
		case rec, ok := <-records:
			if !ok {
				return nil
			}
			if err := r.accept(ctx, rec); err != nil {
				return err
			}
		}
	}
}

// accept applies the dedup gate and commits one record. The key is recorded
// only after a successful commit so a failed write can be retried without
// being suppressed.
func (r *QueryRunner) accept(ctx context.Context, rec Record) error {
	if rec.Err != nil {
		r.log.Warn().Err(rec.Err).Uint64("block", rec.Block).Msg("skipping unprocessable record")
		return nil
	}

	if rec.Key != "" && r.keys.Contains(rec.Key) {
		r.log.Trace().Str("key", rec.Key).Msg("duplicate record suppressed")
		return nil
	}

	if err := r.Committer.Commit(ctx, rec); err != nil {
		return err
	}

	if rec.Key != "" {
		r.keys.Add(rec.Key)
	}
	r.markCommitted(rec.Block)
	return nil
}

func (r *QueryRunner) markCommitted(block uint64) {
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	if block > r.commitMax {
		r.commitMax = block
	}
}

func (r *QueryRunner) setRangeCovered(block uint64) {
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	if block > r.rangeCovered {
		r.rangeCovered = block
	}
}

// lastConfirmedBlock is the highest block whose records have all been
// committed or whose range shards have been fully processed. It is the safe
// resume point for catch-up (the block itself is re-fetched inclusively and
// duplicates are removed by the key set).
func (r *QueryRunner) lastConfirmedBlock() uint64 {
	r.progressMu.Lock()
	defer r.progressMu.Unlock()
	if r.commitMax > r.rangeCovered {
		return r.commitMax
	}
	return r.rangeCovered
}

func (r *QueryRunner) saveCheckpoint(ctx context.Context, nextBlock uint64) error {
	if r.Checkpoint == nil {
		return nil
	}
	return r.Checkpoint.Save(ctx, &Checkpoint{
		QueryName:   r.Name,
		StartBlock:  r.StartBlock,
		ShardBlocks: r.Opts.ShardBlocks,
		NextBlock:   nextBlock,
	})
}

// fanInRecords merges the Records channels of several subscriptions into one
// channel that is closed when every upstream channel has closed or ctx is
// canceled.
func fanInRecords(ctx context.Context, subs []Subscription) <-chan Record {
	out := make(chan Record, 256)
	var wg sync.WaitGroup

	for _, sub := range subs {
		wg.Add(1)
		go func(s Subscription) {
			defer wg.Done()
			ch := s.Records()
			for {
				select {
				case <-ctx.Done():
					return
				case rec, ok := <-ch:
					if !ok {
						return
					}
					select {
					case out <- rec:
					case <-ctx.Done():
						return
					}
				}
			}
		}(sub)
	}

	go func() {
		wg.Wait()
		close(out)
	}()

	return out
}

// waitBackoff sleeps for base*2^attempt (capped at 64x) and returns false if
// the context is canceled while waiting.
func waitBackoff(ctx context.Context, base time.Duration, attempt int) bool {
	if base <= 0 {
		return ctx.Err() == nil
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	delay := base * time.Duration(1<<uint(attempt))

	timer := time.NewTimer(delay)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// Job is one independently supervised query workload.
type Job func(ctx context.Context) error

// RunJobs runs all jobs concurrently and supervises their lifecycle:
//
//   - When parent is canceled (interrupt signal), the derived context is
//     canceled; every job is awaited so in-flight work can finish, and RunJobs
//     returns nil for cancellation.
//   - When any job returns a fatal error, the run context is canceled so the
//     other jobs stop initiating new requests, all jobs are awaited (their
//     in-flight commits complete), and the first fatal error is returned.
//
// This guarantees one query's failure never closes or starves another query's
// channels prematurely.
func RunJobs(parent context.Context, jobs []Job) error {
	if len(jobs) == 0 {
		return nil
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstFatal error
	var cancelOnce sync.Once

	for _, job := range jobs {
		wg.Add(1)
		go func(j Job) {
			defer wg.Done()
			err := j(ctx)
			if err == nil {
				return
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return
			}

			mu.Lock()
			if firstFatal == nil {
				firstFatal = err
			}
			mu.Unlock()

			// Stop the other jobs from starting new requests.
			cancelOnce.Do(cancel)
		}(job)
	}

	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	return firstFatal
}
