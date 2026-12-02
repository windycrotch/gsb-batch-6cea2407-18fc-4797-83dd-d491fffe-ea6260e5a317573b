package chainservice

import (
	"context"
	"math/big"
	"sync"
	"time"

	"github.com/chainbound/apollo/dsl"
	apolloTypes "github.com/chainbound/apollo/types"
)

// RunHybridMethods runs a query that contains top-level contract methods in
// hybrid fashion:
//
//   - Historical phase: call the methods once per BlockInterval step over
//     [StartBlock, EndBlock], exactly like the historical method mode.
//   - Live phase: after the historical range is fed, tick every
//     BlockInterval seconds and call the methods at the latest block (the
//     same cadence as realtime method mode).
//
// Every aggregated CallResult is handed to emit serially from a single
// collector goroutine, so the caller's evaluation/output path stays serialized
// per query. When ctx is canceled the feeder stops sending new blocks, the
// method caller drains in-flight block calls, and the collector drains the
// result channel before this function returns — in-flight results are
// persisted by emit before shutdown completes.
func (c *ChainService) RunHybridMethods(ctx context.Context, query *dsl.QuerySchema, emit func(apolloTypes.CallResult) error) error {
	jobCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	blocks := make(chan *big.Int)
	results := make(chan apolloTypes.CallResult, 128)

	var callerWg sync.WaitGroup
	callerWg.Add(1)
	go func() {
		defer callerWg.Done()
		// realtime=false: keep the on-chain block timestamp instead of
		// overwriting it with wall-clock time.
		c.RunMethodCaller(query, false, blocks, results)
	}()

	var collectorWg sync.WaitGroup
	collectorWg.Add(1)
	var emitErr error
	var emitOnce sync.Once
	go func() {
		defer collectorWg.Done()
		for res := range results {
			if res.Err != nil {
				c.logger.Warn().Str("query", query.Name).Err(res.Err).Msg("hybrid method call error")
				continue
			}

			if err := emit(res); err != nil {
				emitOnce.Do(func() {
					emitErr = err
					cancel()
				})
				// Keep draining so the method caller can finish and close the
				// result channel; the process is heading for shutdown anyway.
				continue
			}
		}
	}()

	interval := query.BlockInterval
	if interval <= 0 {
		interval = 1
	}
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	// Feed the historical block steps first.
	stopped := false
	for b := query.StartBlock; b < query.EndBlock && !stopped; b += interval {
		select {
		case blocks <- big.NewInt(b):
		case <-jobCtx.Done():
			stopped = true
		}
	}

	// Then switch to periodic latest-block polling.
	for !stopped {
		select {
		case <-jobCtx.Done():
			stopped = true
		case <-ticker.C:
			select {
			case blocks <- nil: // nil block number => latest
			case <-jobCtx.Done():
				stopped = true
			}
		}
	}

	// Closing blocks makes RunMethodCaller stop its range loop, wait for
	// in-flight block goroutines and close results.
	close(blocks)
	callerWg.Wait()
	collectorWg.Wait()

	if emitErr != nil {
		return emitErr
	}
	return ctx.Err()
}
