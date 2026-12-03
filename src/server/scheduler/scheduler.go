package scheduler

/**
 * scheduler.go - schedule operations on backends and manages them
 *
 * @author Yaroslav Pogrebnyak <yyyaroslav@gmail.com>
 */

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/yyyar/gobetween/core"
	"github.com/yyyar/gobetween/discovery"
	"github.com/yyyar/gobetween/healthcheck"
	"github.com/yyyar/gobetween/logging"
	"github.com/yyyar/gobetween/metrics"
	"github.com/yyyar/gobetween/stats"
	"github.com/yyyar/gobetween/stats/counters"
)

/**
 * ErrSchedulerStopped is returned by election requests after the scheduler
 * has been stopped (or while it is stopping). It gives callers a definite
 * result instead of blocking forever on channels whose actor is gone.
 */
var ErrSchedulerStopped = errors.New("scheduler is stopped")

/**
 * Backend Operation action
 */
type OpAction int

/**
 * Constants for backend operation
 */
const (
	IncrementConnection OpAction = iota
	DecrementConnection
	IncrementRefused
	IncrementTx
	IncrementRx
	// ConfirmConnection marks a lease whose backend connection was
	// successfully established. It bumps cumulative total connections
	// only; the active slot was reserved at election time.
	ConfirmConnection
)

/**
 * Operation on backend
 */
type Op struct {
	target core.Target
	op     OpAction
	param  interface{}
}

/**
 * Request to elect backend
 */
type ElectRequest struct {
	Context  core.Context
	Response chan core.Backend
	Err      chan error

	// reserve asks the actor to atomically claim one active-connection
	// slot for the elected backend as part of the election. The caller
	// receives a Lease that must be Released exactly once.
	reserve bool
}

/**
 * Lease represents exactly one accounted backend connection attempt.
 *
 * A lease is created together with backend election (the active counter
 * is incremented atomically by the scheduler actor, so leastconn and
 * max_connections see every in-flight attempt) and must be released
 * exactly once when the connection operation terminates for any reason
 * (normal close, timeout, dial failure, proxy protocol failure, ...).
 *
 * Release is idempotent, so deferring it is safe even if several return
 * paths or a double close attempt occur.
 */
type Lease struct {
	scheduler *Scheduler
	backend   core.Backend

	releaseOnce sync.Once
}

/**
 * Backend snapshot elected for this lease
 */
func (l *Lease) Backend() core.Backend {
	return l.backend
}

/**
 * Target of the leased backend
 */
func (l *Lease) Target() core.Target {
	return l.backend.Target
}

/**
 * Confirm that the backend connection was successfully established.
 * Updates cumulative statistics.
 */
func (l *Lease) Confirm() {
	l.scheduler.ConfirmConnection(l.backend)
}

/**
 * Release the accounting slot exactly once. Never blocks for long and
 * never panics when the scheduler is stopping/stopped.
 */
func (l *Lease) Release() {
	l.releaseOnce.Do(func() {
		l.scheduler.DecrementConnection(l.backend)
	})
}

/**
 * Scheduler
 */
type Scheduler struct {

	/* Balancer impl */
	Balancer core.Balancer

	/* Discovery impl */
	Discovery *discovery.Discovery

	/* Healthcheck impl */
	Healthcheck *healthcheck.Healthcheck

	/* ----- backends ------*/

	/* Current cached backends map. Only the actor goroutine mutates it. */
	backends map[core.Target]*core.Backend

	/* Stats */
	StatsHandler *stats.Handler

	/* ----- channels ----- */

	/* Backend operation channel */
	ops chan Op

	/* Elect backend channel */
	elect chan ElectRequest

	/* stop is closed once to request shutdown. A closed channel is also
	 * the authoritative "stopping/stopped" marker watched by every
	 * producer so that connection goroutines can never block on a
	 * dead actor or write into released state. */
	stop chan struct{}

	/* actorDone is closed by the actor goroutine when it exits */
	actorDone chan struct{}

	/* Guarantees Stop() is idempotent */
	stopOnce sync.Once
}

/**
 * Start scheduler
 */
func (this *Scheduler) Start() {

	log := logging.For("scheduler")

	log.Info("Starting scheduler ", this.StatsHandler.Name)

	this.ops = make(chan Op)
	this.elect = make(chan ElectRequest)
	this.stop = make(chan struct{})
	this.actorDone = make(chan struct{})
	this.backends = make(map[core.Target]*core.Backend)

	this.Discovery.Start()
	this.Healthcheck.Start()

	// backends stats pusher ticker
	backendsPushTicker := time.NewTicker(2 * time.Second)

	/**
	 * Goroutine updates and manages backends
	 */
	go func() {
		defer close(this.actorDone)

		for {
			select {

			/* ----- discovery ----- */

			// handle newly discovered backends
			case backends := <-this.Discovery.Discover():
				this.HandleBackendsUpdate(backends)
				this.sendTargetsToHealthcheck(this.Targets())
				this.sendTargetsToBackendsCounter(this.Targets())

			/* ------ healthcheck ----- */

			// handle backend healthcheck result
			case checkResult := <-this.Healthcheck.Out:
				this.HandleBackendLiveChange(checkResult.Target, checkResult.Status == healthcheck.Healthy)

			/* ----- stats ----- */

			// push current backends to stats handler
			case <-backendsPushTicker.C:
				this.StatsHandler.PushBackends(this.Backends())

			// handle new bandwidth stats of a backend
			case bs := <-this.StatsHandler.BackendsCounter.Out:
				this.HandleBackendStatsChange(bs.Target, &bs)

			/* ----- operations ----- */

			// handle backend operation
			case op := <-this.ops:
				this.HandleOp(op)

			// elect backend
			case electReq := <-this.elect:
				this.HandleBackendElect(electReq)

			/* ----- stop ----- */

			// handle scheduler stop
			case <-this.stop:
				log.Info("Stopping scheduler ", this.StatsHandler.Name)
				backendsPushTicker.Stop()
				this.Discovery.Stop()
				this.Healthcheck.Stop()
				metrics.RemoveServer(fmt.Sprintf("%s", this.StatsHandler.Name), this.backends)
				return
			}
		}
	}()
}

/**
 * Returns targets of current backends
 */
func (this *Scheduler) Targets() []core.Target {

	keys := make([]core.Target, 0, len(this.backends))
	for k := range this.backends {
		keys = append(keys, k)
	}

	return keys
}

/**
 * Return current backends
 */
func (this *Scheduler) Backends() []core.Backend {

	backends := make([]core.Backend, 0, len(this.backends))
	for _, b := range this.backends {
		backends = append(backends, *b)
	}

	return backends
}

/**
 * Send targets to healthcheck coordinator without blocking on shutdown
 */
func (this *Scheduler) sendTargetsToHealthcheck(targets []core.Target) {
	select {
	case this.Healthcheck.In <- targets:
	case <-this.stop:
	}
}

/**
 * Send targets to bandwidth counter without blocking on shutdown
 */
func (this *Scheduler) sendTargetsToBackendsCounter(targets []core.Target) {
	select {
	case this.StatsHandler.BackendsCounter.In <- targets:
	case <-this.stop:
	}
}

/**
 * Updated backend stats
 */
func (this *Scheduler) HandleBackendStatsChange(target core.Target, bs *counters.BandwidthStats) {

	backend, ok := this.backends[target]
	if !ok {
		logging.For("scheduler").Warn("No backends for checkResult ", target)
		return
	}

	backend.Stats.RxBytes = bs.RxTotal
	backend.Stats.TxBytes = bs.TxTotal
	backend.Stats.RxSecond = bs.RxSecond
	backend.Stats.TxSecond = bs.TxSecond

	metrics.ReportHandleBackendStatsChange(fmt.Sprintf("%s", this.StatsHandler.Name), target, this.backends)
}

/**
 * Updated backend live status
 */
func (this *Scheduler) HandleBackendLiveChange(target core.Target, live bool) {

	backend, ok := this.backends[target]
	if !ok {
		logging.For("scheduler").Warn("No backends for checkResult ", target)
		return
	}

	backend.Stats.Live = live

	metrics.ReportHandleBackendLiveChange(fmt.Sprintf("%s", this.StatsHandler.Name), target, live)
}

/**
 * Update backends map
 */
func (this *Scheduler) HandleBackendsUpdate(backends []core.Backend) {

	// first mark all existing backends as not discovered
	for _, b := range this.backends {
		b.Stats.Discovered = false
	}

	for _, b := range backends {
		oldB, ok := this.backends[b.Target]

		if ok {
			// if we have this backend, update it's discovery properties
			oldB.MergeFrom(b)
			// mark found backend as discovered
			oldB.Stats.Discovered = true
			continue
		}

		b := b // b has to be local variable in order to make unique pointers
		b.Stats.Discovered = true
		this.backends[b.Target] = &b

		b.Stats.Live = this.Healthcheck.InitialBackendHealthCheckStatus() == healthcheck.Healthy
	}

	// Remove backends that are no longer discovered and have no active
	// connections (leases). A backend with active connections is retained
	// (and already excluded from election by the Discovered filter) until
	// its last lease is released; HandleOp reaps it eagerly at that point.
	for t, b := range this.backends {
		if b.Stats.Discovered || b.Stats.ActiveConnections > 0 {
			continue
		}

		metrics.RemoveBackend(this.StatsHandler.Name, b)

		delete(this.backends, t)
	}
}

/**
 * Perform backend election
 */
func (this *Scheduler) HandleBackendElect(req ElectRequest) {

	// Filter only live and discovered backends. A backend removed from the
	// discovery snapshot keeps Discovered=false even if an old snapshot still
	// contains it, so it can never be elected again.
	var backends []*core.Backend
	for _, b := range this.backends {

		if !b.Stats.Live {
			continue
		}

		if !b.Stats.Discovered {
			continue
		}

		backends = append(backends, b)
	}

	// Elect backend (the balancer chain already applies max_connections
	// filtering against the very same ActiveConnections counters).
	backend, err := this.Balancer.Elect(req.Context, backends)
	if err != nil {
		req.Err <- err
		return
	}

	if req.reserve {
		// Atomically claim one active slot in the same actor step as the
		// election. Because all elections and counter mutations are
		// serialized by this goroutine, concurrent elections observe
		// the reserved slots and max_connections / leastconn stay
		// consistent. The matching release happens exactly once via Lease.
		backend.Stats.ActiveConnections++

		metrics.ReportHandleOp(fmt.Sprintf("%s", this.StatsHandler.Name), backend.Target, this.backends)
	}

	req.Response <- *backend
}

/**
 * Handle operation on the backend
 */
func (this *Scheduler) HandleOp(op Op) {

	// Traffic operations are forwarded to the stats handler without
	// touching backend connection counters.
	switch op.op {
	case IncrementTx:
		this.StatsHandler.PushTraffic(core.ReadWriteCount{CountWrite: op.param.(uint), Target: op.target})
		return
	case IncrementRx:
		this.StatsHandler.PushTraffic(core.ReadWriteCount{CountRead: op.param.(uint), Target: op.target})
		return
	}

	log := logging.For("scheduler")

	backend, ok := this.backends[op.target]
	if !ok {
		// The backend was already removed from the pool. Connection
		// accounting for it is no longer needed; never fabricate state.
		log.Warn("Trying op ", op.op, " on not tracked target ", op.target)
		return
	}

	switch op.op {
	case IncrementRefused:
		backend.Stats.RefusedConnections++
	case IncrementConnection:
		backend.Stats.ActiveConnections++
		backend.Stats.TotalConnections++
	case ConfirmConnection:
		backend.Stats.TotalConnections++
	case DecrementConnection:
		if backend.Stats.ActiveConnections > 0 {
			backend.Stats.ActiveConnections--
		} else {
			// Defensive invariant guard: a decrement without a matching
			// increment must never underflow the unsigned counter. With
			// lease-based exactly-once release this branch is not expected.
			log.Error("Decrement connection for ", op.target,
				" but active connections already zero; ignoring extra decrement")
		}

		// Eagerly reap a backend that discovery removed once its last
		// lease has been released. It is already ineligible for election
		// (Discovered=false); deleting it here keeps REST stats and the
		// backend map strictly aligned with the lifecycle.
		if !backend.Stats.Discovered && backend.Stats.ActiveConnections == 0 {
			metrics.RemoveBackend(this.StatsHandler.Name, backend)
			delete(this.backends, op.target)
		}
	default:
		log.Warn("Don't know how to handle op ", op.op)
	}

	metrics.ReportHandleOp(fmt.Sprintf("%s", this.StatsHandler.Name), op.target, this.backends)
}

/**
 * Stop scheduler. Idempotent and waits until the actor goroutine has
 * exited. All public operations become non-blocking and return a definite
 * error / drop their accounting once stopping begins.
 */
func (this *Scheduler) Stop() {
	// Start was never called: channels/actor do not exist.
	if this.stop == nil {
		return
	}

	this.stopOnce.Do(func() {
		close(this.stop)
	})

	// Wait for the actor to finish its shutdown sequence. If Start was
	// never called actorDone is nil and there is nothing to wait for.
	if this.actorDone != nil {
		<-this.actorDone
	}
}

/**
 * submitOp delivers an accounting operation to the actor. It never blocks
 * once the scheduler is stopping/stopped: the operation is simply dropped
 * because the scheduler state is being torn down and no longer observed.
 */
func (this *Scheduler) submitOp(op Op) {
	select {
	case this.ops <- op:
	case <-this.stop:
	}
}

/**
 * sendElect hands an election request to the actor or fails immediately
 * when the scheduler is stopped. Reply channels are buffered so the actor
 * can always deliver its result even if the caller gave up.
 */
func (this *Scheduler) sendElect(r ElectRequest) error {
	select {
	case this.elect <- r:
		return nil
	case <-this.stop:
		return ErrSchedulerStopped
	}
}

/**
 * Take elect backend for proxying.
 *
 * Kept for the UDP server and other callers that manage their own
 * increment/decrement pair. The election itself does not reserve a
 * connection slot.
 */
func (this *Scheduler) TakeBackend(context core.Context) (*core.Backend, error) {

	r := ElectRequest{
		Context:  context,
		Response: make(chan core.Backend, 1),
		Err:      make(chan error, 1),
	}

	if err := this.sendElect(r); err != nil {
		return nil, err
	}

	select {
	case err := <-r.Err:
		return nil, err
	case backend := <-r.Response:
		b := backend
		return &b, nil
	case <-this.stop:
		return nil, ErrSchedulerStopped
	}
}

/**
 * Acquire elects a backend and atomically reserves one active connection
 * slot for it. The returned Lease must have Release called exactly once
 * on every terminal path of the connection.
 *
 * Returns ErrSchedulerStopped (or the balancer error) without a lease
 * when no backend can be elected or the scheduler is stopping.
 */
func (this *Scheduler) Acquire(context core.Context) (*Lease, error) {

	r := ElectRequest{
		Context:  context,
		Response: make(chan core.Backend, 1),
		Err:      make(chan error, 1),
		reserve:  true,
	}

	if err := this.sendElect(r); err != nil {
		return nil, err
	}

	select {
	case err := <-r.Err:
		return nil, err
	case backend := <-r.Response:
		b := backend
		return &Lease{
			scheduler: this,
			backend:   b,
		}, nil
	case <-this.stop:
		return nil, ErrSchedulerStopped
	}
}

/**
 * Increment connection refused count for backend
 */
func (this *Scheduler) IncrementRefused(backend core.Backend) {
	this.submitOp(Op{backend.Target, IncrementRefused, nil})
}

/**
 * Increment backend connection counter
 */
func (this *Scheduler) IncrementConnection(backend core.Backend) {
	this.submitOp(Op{backend.Target, IncrementConnection, nil})
}

/**
 * Decrement backends connection counter
 */
func (this *Scheduler) DecrementConnection(backend core.Backend) {
	this.submitOp(Op{backend.Target, DecrementConnection, nil})
}

/**
 * Confirm established backend connection (cumulative total only)
 */
func (this *Scheduler) ConfirmConnection(backend core.Backend) {
	this.submitOp(Op{backend.Target, ConfirmConnection, nil})
}

/**
 * Increment Rx stats for backend
 */
func (this *Scheduler) IncrementRx(backend core.Backend, c uint) {
	this.submitOp(Op{backend.Target, IncrementRx, c})
}

/**
 * Increment Tx stats for backends
 */
func (this *Scheduler) IncrementTx(backend core.Backend, c uint) {
	this.submitOp(Op{backend.Target, IncrementTx, c})
}
