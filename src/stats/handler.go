package stats

/**
 * handler.go - server stats handler
 *
 * @author Yaroslav Pogrebnyak <yyyaroslav@gmail.com>
 */

import (
	"fmt"
	"sync"
	"time"

	"github.com/yyyar/gobetween/core"
	"github.com/yyyar/gobetween/metrics"
	"github.com/yyyar/gobetween/stats/counters"
)

const (
	/* Stats update interval */
	INTERVAL = 2 * time.Second
)

/**
 * Handler processess data from server
 */
type Handler struct {

	/* Server's name */
	Name string

	/* Server counter */
	serverCounter *counters.BandwidthCounter
	/* Backends counters */
	BackendsCounter *counters.BackendsBandwidthCounter

	/* Current stats */
	latestStats Stats

	/* latestStatsMu guards latestStats, which is read by REST handlers
	 * while the processor goroutine updates it. */
	latestStatsMu sync.RWMutex

	/* ----- channels ----- */

	/* Server traffic data */
	Traffic chan core.ReadWriteCount

	/* Server current connections count */
	Connections chan uint

	/* Current backends pool */
	Backends chan []core.Backend

	/* Channel for indicating stop request. Closed once by Stop. */
	stopChan chan struct{}

	/* done is closed when the handler is stopping; safe Push* methods
	 * select on it so producers never block or send on released channels. */
	done chan struct{}

	/* Guarantees Stop() is idempotent */
	stopOnce sync.Once

	/* Guarantees done is closed exactly once by the processor loop */
	doneOnce sync.Once

	/* Input channel for latest stats */
	ServerStats chan counters.BandwidthStats
}

/**
 * Creates new stats handler for the server
 * with name 'name'
 */
func NewHandler(name string) *Handler {

	handler := &Handler{
		Name:        name,
		ServerStats: make(chan counters.BandwidthStats, 1),
		Traffic:     make(chan core.ReadWriteCount),
		Connections: make(chan uint),
		Backends:    make(chan []core.Backend),
		stopChan:    make(chan struct{}),
		done:        make(chan struct{}),
		latestStats: Stats{
			RxTotal:  0,
			TxTotal:  0,
			RxSecond: 0,
			TxSecond: 0,
			Backends: []core.Backend{},
		},
	}

	handler.serverCounter = counters.NewBandwidthCounter(INTERVAL, handler.ServerStats)
	handler.BackendsCounter = counters.NewBackendsBandwidthCounter()

	Store.Lock()
	Store.handlers[name] = handler
	Store.Unlock()

	return handler
}

/**
 * Start handler work asynchroniously
 */
func (this *Handler) Start() {

	this.serverCounter.Start()
	this.BackendsCounter.Start()

	go func() {

		for {
			select {

			/* stop stats processor requested */
			case <-this.stopChan:

				// Mark producer-facing pushes as rejected. Data channels
				// are deliberately NOT closed: in-flight producers and the
				// detached counter-forwarding goroutines may still reference
				// them, and sending on a closed channel would panic.
				this.doneOnce.Do(func() {
					close(this.done)
				})

				this.serverCounter.Stop()
				this.BackendsCounter.Stop()

				Store.Lock()
				delete(Store.handlers, this.Name)
				Store.Unlock()

				return

			/* New server stats available */
			case b := <-this.ServerStats:
				this.latestStatsMu.Lock()
				this.latestStats.RxTotal = b.RxTotal
				this.latestStats.TxTotal = b.TxTotal
				this.latestStats.RxSecond = b.RxSecond
				this.latestStats.TxSecond = b.TxSecond
				this.latestStatsMu.Unlock()

				metrics.ReportHandleStatsChange(fmt.Sprintf("%s", this.Name), b)

			/* New server backends with stats available */
			case backends := <-this.Backends:
				this.latestStatsMu.Lock()
				this.latestStats.Backends = backends
				this.latestStatsMu.Unlock()

			/* New sever connections count available */
			case connections := <-this.Connections:
				this.latestStatsMu.Lock()
				this.latestStats.ActiveConnections = connections
				this.latestStatsMu.Unlock()

				metrics.ReportHandleConnectionsChange(fmt.Sprintf("%s", this.Name), connections)

			/* New traffic stats available */
			case rwc := <-this.Traffic:
				// forward to counters
				go func() {
					this.serverCounter.PushTraffic(rwc)
					this.BackendsCounter.PushTraffic(rwc)
				}()
			}
		}
	}()
}

/**
 * Snapshot of the latest stats safe for concurrent REST reads
 */
func (this *Handler) Snapshot() Stats {
	this.latestStatsMu.RLock()
	defer this.latestStatsMu.RUnlock()
	return this.latestStats
}

/**
 * Push traffic stats; drops the value when the handler is stopping.
 */
func (this *Handler) PushTraffic(rwc core.ReadWriteCount) {
	select {
	case this.Traffic <- rwc:
	case <-this.done:
	}
}

/**
 * Push current client connections count; drops when stopping.
 */
func (this *Handler) PushConnections(count uint) {
	select {
	case this.Connections <- count:
	case <-this.done:
	}
}

/**
 * Push current backends snapshot; drops when stopping.
 */
func (this *Handler) PushBackends(backends []core.Backend) {
	select {
	case this.Backends <- backends:
	case <-this.done:
	}
}

/**
 * Request handler stop and clear resources. Idempotent and does not block
 * on the processor goroutine.
 */
func (this *Handler) Stop() {
	this.stopOnce.Do(func() {
		close(this.stopChan)
	})
}
