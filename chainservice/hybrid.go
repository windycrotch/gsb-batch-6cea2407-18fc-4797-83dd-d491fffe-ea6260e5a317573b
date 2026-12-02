package chainservice

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/generate"
	"github.com/chainbound/apollo/hybrid"
	apolloTypes "github.com/chainbound/apollo/types"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

// logProcessingConcurrency bounds parallel log decoding / method calls inside
// one backfill shard.
const logProcessingConcurrency = 16

// HybridSource adapts one Apollo query to the hybrid orchestration core.
// It reuses the shared ChainService clients and rate limiter, so all queries
// on the same chain share one connection pool and one request budget.
type HybridSource struct {
	svc     *ChainService
	query   *dsl.QuerySchema
	targets []*hybridTarget
}

type hybridTarget struct {
	id         string
	chain      apolloTypes.Chain
	global     bool
	contract   *dsl.ContractSchema // nil for global events
	event      *dsl.EventSchema
	abi        abi.ABI
	address    common.Address // zero address for global events
	topic      common.Hash
	indexed    map[string]int
	outputName string
}

// NewHybridSource builds the event targets of a query. It returns an error if
// any event topic cannot be generated.
func NewHybridSource(svc *ChainService, query *dsl.QuerySchema) (*HybridSource, error) {
	s := &HybridSource{svc: svc, query: query}

	for _, cs := range query.ContractSchemas {
		for _, ev := range cs.Events {
			topic, err := generate.GetTopic(ev.Name(), cs.Abi)
			if err != nil {
				return nil, fmt.Errorf("query %s contract event %s: %w", query.Name, ev.Name(), err)
			}

			s.targets = append(s.targets, &hybridTarget{
				id:       fmt.Sprintf("%s/contract/%s/%s", query.Name, cs.Address().Hex(), ev.Name()),
				chain:    query.Chain,
				global:   false,
				contract: cs,
				event:    ev,
				abi:      cs.Abi,
				address:  cs.Address(),
				topic:    topic,
				indexed:  buildIndexedMap(cs.Abi.Events[ev.Name()], ev.Outputs()),
			})
		}
	}

	for _, ev := range query.EventSchemas {
		topic, err := generate.GetTopic(ev.Name(), ev.Abi)
		if err != nil {
			return nil, fmt.Errorf("query %s global event %s: %w", query.Name, ev.Name(), err)
		}

		s.targets = append(s.targets, &hybridTarget{
			id:         fmt.Sprintf("%s/global/%s", query.Name, ev.Name()),
			chain:      query.Chain,
			global:     true,
			event:      ev,
			abi:        ev.Abi,
			address:    common.Address{},
			topic:      topic,
			indexed:    buildIndexedMap(ev.Abi.Events[ev.Name()], ev.Outputs()),
			outputName: ev.OutputName(),
		})
	}

	if len(s.targets) == 0 {
		return nil, fmt.Errorf("query %s has no event targets", query.Name)
	}

	return s, nil
}

func buildIndexedMap(abiEvent abi.Event, outputs []string) map[string]int {
	indexedEvents := make(map[string]int)
	// Collect the indexes for the events that are "indexed" (they appear in
	// the topics of the log). The first topic is always the event signature.
	for i, arg := range abiEvent.Inputs {
		if arg.Indexed {
			for _, o := range outputs {
				if arg.Name == o {
					indexedEvents[arg.Name] = i + 1
				}
			}
		}
	}
	return indexedEvents
}

func (s *HybridSource) targetByID(id string) *hybridTarget {
	for _, t := range s.targets {
		if t.id == id {
			return t
		}
	}
	return nil
}

// Targets implements hybrid.Source.
func (s *HybridSource) Targets() []hybrid.Target {
	out := make([]hybrid.Target, 0, len(s.targets))
	for _, t := range s.targets {
		out = append(out, hybrid.Target{ID: t.id})
	}
	return out
}

// Head implements hybrid.Source.
func (s *HybridSource) Head(ctx context.Context, target hybrid.Target) (uint64, error) {
	t := s.targetByID(target.ID)
	if t == nil {
		return 0, fmt.Errorf("unknown target %s", target.ID)
	}
	return s.svc.HeadBlock(ctx, t.chain)
}

// LogKey returns the stable identity of a log: block hash plus log index
// (with block number/tx index as human-readable corroboration).
func LogKey(log types.Log) string {
	return fmt.Sprintf("%s|%d|%d|%d", log.BlockHash.Hex(), log.BlockNumber, log.TxIndex, log.Index)
}

// Backfill implements hybrid.Source: fetch one inclusive shard for the target
// with adaptive chunking and process every log into a Record.
func (s *HybridSource) Backfill(ctx context.Context, target hybrid.Target, from, to uint64) ([]hybrid.Record, error) {
	t := s.targetByID(target.ID)
	if t == nil {
		return nil, fmt.Errorf("unknown target %s", target.ID)
	}

	addresses := []common.Address(nil)
	if !t.global {
		addresses = []common.Address{t.address}
	}

	logs, err := s.svc.FetchLogsRange(ctx, t.chain, addresses, t.topic, from, to)
	if err != nil {
		return nil, err
	}

	return s.processLogs(ctx, t, logs), nil
}

// processLogs decodes logs with bounded concurrency and preserves the input
// order in the returned record slice. Logs that decode to nil (e.g. empty
// data for an event we are not interested in) are omitted.
func (s *HybridSource) processLogs(ctx context.Context, t *hybridTarget, logs []types.Log) []hybrid.Record {
	records := make([]hybrid.Record, len(logs))
	sem := make(chan struct{}, logProcessingConcurrency)
	var wg sync.WaitGroup

	for i := range logs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, log types.Log) {
			defer wg.Done()
			defer func() { <-sem }()

			rec := hybrid.Record{Key: LogKey(log), Block: log.BlockNumber}
			cr, err := s.processTargetLog(ctx, t, log)
			if err != nil {
				rec.Err = err
			} else if cr == nil {
				// Not a matching/decodable log for this target; leave Value nil
				// and mark it for omission by the caller below.
				rec.Key = ""
			} else {
				rec.Value = cr
			}
			records[i] = rec
		}(i, logs[i])
	}
	wg.Wait()

	out := make([]hybrid.Record, 0, len(records))
	for _, rec := range records {
		if rec.Key == "" && rec.Value == nil && rec.Err == nil {
			continue
		}
		out = append(out, rec)
	}
	return out
}

// processTargetLog mirrors the per-log processing of the historical paths:
// unpack the event, run any methods attached to the event at their block
// offsets, and aggregate everything into one CallResult.
func (s *HybridSource) processTargetLog(ctx context.Context, t *hybridTarget, log types.Log) (*apolloTypes.CallResult, error) {
	identifier := t.address.String()
	resultType := apolloTypes.Event

	if t.global {
		identifier = t.outputName
		resultType = apolloTypes.GlobalEvent
	}

	result, err := s.svc.HandleLog(log, t.chain, identifier, t.abi, t.event, t.indexed)
	if err != nil {
		return nil, fmt.Errorf("handling log: %w", err)
	}
	if result == nil {
		return nil, nil
	}

	results := []*apolloTypes.CallResult{result}
	for _, method := range t.event.Methods {
		s.svc.rateLimiter.Take()
		address := t.address
		eventABI := t.abi
		if t.global {
			address = log.Address
		}
		callResult, err := s.svc.callMethod(t.chain, address, eventABI, method,
			big.NewInt(int64(log.BlockNumber)+method.BlockOffset))
		if err != nil {
			return nil, fmt.Errorf("calling method on event: %w", err)
		}
		results = append(results, callResult)
	}

	callResult := aggregateCallResults(results...)
	callResult.Type = resultType
	callResult.QueryName = s.query.Name
	return callResult, nil
}

// Subscribe implements hybrid.Source. It first attempts a real JSON-RPC log
// subscription; HTTP-only endpoints (which return rpc.ErrNotificationsUnsupported)
// transparently fall back to a polling subscription over eth_getLogs.
func (s *HybridSource) Subscribe(ctx context.Context, target hybrid.Target, fromBlock uint64) (hybrid.Subscription, error) {
	t := s.targetByID(target.ID)
	if t == nil {
		return nil, fmt.Errorf("unknown target %s", target.ID)
	}

	rlClient := s.svc.clients[t.chain]
	s.svc.rateLimiter.Take()

	logCh := make(chan types.Log, 256)
	subCtx, cancel := context.WithCancel(ctx)

	sub, err := rlClient.SubscribeFilterLogs(subCtx, ethereum.FilterQuery{
		Addresses: addressesFor(t),
		Topics:    [][]common.Hash{{t.topic}},
	}, logCh)
	if err == nil {
		s.svc.logger.Debug().Str("query", s.query.Name).Str("target", t.id).Msg("subscribed to logs")
		return newPushSubscription(subCtx, cancel, sub, logCh, s, t), nil
	}
	cancel()

	if errors.Is(err, rpc.ErrNotificationsUnsupported) {
		s.svc.logger.Info().Str("chain", string(t.chain)).Msg("RPC endpoint does not support subscriptions; using block polling")
		return newPollingSubscription(ctx, s, t, fromBlock, s.pollInterval()), nil
	}

	// Transport-level failure: try one re-dial of the shared client and a
	// single re-subscribe before handing the error to the reconnect loop.
	s.svc.logger.Warn().Err(err).Str("target", t.id).Msg("subscription failed; attempting chain reconnect")
	if reconErr := s.svc.ReconnectChain(ctx, t.chain); reconErr != nil {
		return nil, fmt.Errorf("subscribe logs: %w (reconnect: %v)", err, reconErr)
	}

	rlClient = s.svc.clients[t.chain]
	logCh = make(chan types.Log, 256)
	subCtx, cancel = context.WithCancel(ctx)
	sub, err = rlClient.SubscribeFilterLogs(subCtx, ethereum.FilterQuery{
		Addresses: addressesFor(t),
		Topics:    [][]common.Hash{{t.topic}},
	}, logCh)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("subscribe logs after reconnect: %w", err)
	}

	return newPushSubscription(subCtx, cancel, sub, logCh, s, t), nil
}

func addressesFor(t *hybridTarget) []common.Address {
	if t.global {
		return nil
	}
	return []common.Address{t.address}
}

// pollInterval returns the configured polling interval (default 2s).
func (s *HybridSource) pollInterval() time.Duration {
	if s.svc.pollInterval > 0 {
		return s.svc.pollInterval
	}
	return 2 * time.Second
}

// ---- push subscription adapter -------------------------------------------

type pushSubscription struct {
	records chan hybrid.Record
	errCh   chan error

	sub    ethereum.Subscription
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func newPushSubscription(subCtx context.Context, cancel context.CancelFunc, sub ethereum.Subscription, logCh <-chan types.Log, src *HybridSource, t *hybridTarget) *pushSubscription {
	ps := &pushSubscription{
		records: make(chan hybrid.Record, 256),
		errCh:   make(chan error, 1),
		sub:     sub,
		cancel:  cancel,
	}

	ps.wg.Add(1)
	go func() {
		defer ps.wg.Done()
		for {
			select {
			case <-subCtx.Done():
				return
			case log, ok := <-logCh:
				if !ok {
					return
				}
				rec := hybrid.Record{Key: LogKey(log), Block: log.BlockNumber}
				cr, err := src.processTargetLog(subCtx, t, log)
				if err != nil {
					rec.Err = err
				} else if cr == nil {
					continue
				} else {
					rec.Value = cr
				}

				select {
				case ps.records <- rec:
				case <-subCtx.Done():
					return
				}
			}
		}
	}()

	ps.wg.Add(1)
	go func() {
		defer ps.wg.Done()
		select {
		case err, ok := <-sub.Err():
			if ok && err != nil {
				select {
				case ps.errCh <- err:
				default:
				}
			}
		case <-subCtx.Done():
		}
	}()

	return ps
}

func (p *pushSubscription) Records() <-chan hybrid.Record { return p.records }
func (p *pushSubscription) Err() <-chan error             { return p.errCh }

func (p *pushSubscription) Close() error {
	p.cancel()
	if p.sub != nil {
		p.sub.Unsubscribe()
	}
	p.wg.Wait()
	return nil
}

// ---- polling subscription adapter (HTTP-only nodes) -----------------------

type pollingSubscription struct {
	records chan hybrid.Record
	errCh   chan error

	cancel   context.CancelFunc
	wg       sync.WaitGroup
	src      *HybridSource
	target   *hybridTarget
	interval time.Duration
	cursor   uint64
}

func newPollingSubscription(parent context.Context, src *HybridSource, t *hybridTarget, fromBlock uint64, interval time.Duration) *pollingSubscription {
	ctx, cancel := context.WithCancel(parent)
	p := &pollingSubscription{
		records:  make(chan hybrid.Record, 256),
		errCh:    make(chan error, 1),
		cancel:   cancel,
		src:      src,
		target:   t,
		interval: interval,
		cursor:   fromBlock,
	}

	p.wg.Add(1)
	go p.loop(ctx)
	return p
}

func (p *pollingSubscription) loop(ctx context.Context) {
	defer p.wg.Done()
	defer close(p.records)

	// Poll immediately so the switch bridge overlap is covered promptly.
	if err := p.pollOnce(ctx); err != nil {
		p.sendErr(err)
		return
	}

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		if err := p.pollOnce(ctx); err != nil {
			p.sendErr(err)
			return
		}
	}
}

func (p *pollingSubscription) pollOnce(ctx context.Context) error {
	head, err := p.src.svc.HeadBlock(ctx, p.target.chain)
	if err != nil {
		return fmt.Errorf("polling head: %w", err)
	}
	if p.cursor > head {
		return nil
	}

	recs, err := p.src.Backfill(ctx, hybrid.Target{ID: p.target.id}, p.cursor, head)
	if err != nil {
		return fmt.Errorf("polling range [%d,%d]: %w", p.cursor, head, err)
	}

	for _, rec := range recs {
		select {
		case p.records <- rec:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	p.cursor = head + 1
	return nil
}

func (p *pollingSubscription) sendErr(err error) {
	select {
	case p.errCh <- err:
	default:
	}
}

func (p *pollingSubscription) Records() <-chan hybrid.Record { return p.records }
func (p *pollingSubscription) Err() <-chan error             { return p.errCh }

func (p *pollingSubscription) Close() error {
	p.cancel()
	p.wg.Wait()
	return nil
}

// FetchLogsRange retrieves all logs matching topic/addresses over the
// inclusive range [from, to] using chunked eth_getLogs. A chunk that fails is
// adaptively split in half and retried (the node often rejects ranges that are
// too wide or return too much data). The recursion is bounded by context and a
// split depth so a dead node returns an error instead of spinning forever;
// callers (the hybrid shard loop) own the retry/backoff budget.
func (c *ChainService) FetchLogsRange(ctx context.Context, chain apolloTypes.Chain, addresses []common.Address, topic common.Hash, from, to uint64) ([]types.Log, error) {
	rlClient := c.clients[chain]
	maxDepth := 8

	var fetch func(from, to uint64, depth int) ([]types.Log, error)
	fetch = func(from, to uint64, depth int) ([]types.Log, error) {
		c.rateLimiter.Take()

		reqCtx, cancel := context.WithTimeout(ctx, c.defaultTimeout)
		defer cancel()

		logs, err := rlClient.FilterLogs(reqCtx, ethereum.FilterQuery{
			Addresses: addresses,
			Topics:    [][]common.Hash{{topic}},
			FromBlock: big.NewInt(int64(from)),
			ToBlock:   big.NewInt(int64(to)),
		})
		if err == nil {
			return logs, nil
		}

		// Cannot split a single block further, or hit the adaptive depth cap.
		if from >= to || depth >= maxDepth {
			return nil, fmt.Errorf("eth_getLogs [%d,%d]: %w", from, to, err)
		}

		mid := from + (to-from)/2
		left, err := fetch(from, mid, depth+1)
		if err != nil {
			return nil, err
		}
		right, err := fetch(mid+1, to, depth+1)
		if err != nil {
			return nil, err
		}
		return append(left, right...), nil
	}

	return fetch(from, to, 0)
}
