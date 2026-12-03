// Copyright 2020 Palantir Technologies, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package githubapp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rcrowley/go-metrics"
	"github.com/rs/zerolog"
)

const (
	MetricsKeyQueueLength   = "github.event.queued"
	MetricsKeyActiveWorkers = "github.event.workers"
	MetricsKeyEventAge      = "github.event.age"
	MetricsKeyDroppedEvents = "github.event.dropped"
)

const (
	// values from metrics.NewTimer, which match those used by UNIX load averages
	histogramReservoirSize = 1028
	histogramAlpha         = 0.015
)

// defaultDeliveryHistorySize is the number of terminal delivery lifecycle
// records that an asynchronous scheduler retains for inspection. Older
// records are evicted when the limit is reached.
const defaultDeliveryHistorySize = 4096

var (
	// ErrCapacityExceeded is returned when a scheduler cannot queue an event
	// because its queue is full.
	ErrCapacityExceeded = errors.New("scheduler: capacity exceeded")

	// ErrShuttingDown is returned when a scheduler has stopped accepting new
	// events because it is shutting down. It is distinct from
	// ErrCapacityExceeded so that callers can treat up-capacity events
	// differently from events that arrive while the process is stopping.
	ErrShuttingDown = errors.New("scheduler: shutting down")

	// ErrDuplicateDelivery is returned when a delivery with the same delivery
	// ID is already queued or running. The duplicate delivery is not executed.
	// Once the original delivery finishes, a delivery with the same ID is
	// processed normally as a new event.
	ErrDuplicateDelivery = errors.New("scheduler: delivery already in progress")

	// ErrShutdownTimeout is returned by Shutdown when its context reaches a
	// deadline before all accepted deliveries have finished. Deliveries that
	// never started are marked DeliveryNotStarted.
	ErrShutdownTimeout = errors.New("scheduler: shutdown deadline reached")
)

// DeliveryState describes the lifecycle stage of a webhook delivery accepted
// by an asynchronous scheduler.
type DeliveryState string

const (
	// DeliveryQueued means the delivery was accepted and is waiting for a
	// worker.
	DeliveryQueued DeliveryState = "queued"

	// DeliveryRunning means a worker is currently executing the delivery's
	// handler.
	DeliveryRunning DeliveryState = "running"

	// DeliveryCompleted means the handler finished without returning an error.
	DeliveryCompleted DeliveryState = "completed"

	// DeliveryFailed means the handler returned an error or panicked. The
	// error is reported to the scheduler's AsyncErrorCallback exactly once.
	DeliveryFailed DeliveryState = "failed"

	// DeliveryRejected means the delivery was not accepted, for example
	// because the queue was full, the scheduler was shutting down, or the
	// delivery ID was already in progress. Rejected deliveries are never
	// executed.
	DeliveryRejected DeliveryState = "rejected"

	// DeliveryNotStarted means the delivery was accepted but the scheduler
	// shut down before a worker could start it. The delivery was never
	// executed.
	DeliveryNotStarted DeliveryState = "not_started"
)

// DeliveryLifecycle is a snapshot of the lifecycle of a webhook delivery.
// Asynchronous schedulers report each state transition to a DeliveryObserver
// and retain recent records for inspection with DeliveryStatus.
type DeliveryLifecycle struct {
	// DeliveryID is the value of the X-GitHub-Delivery header, if present.
	DeliveryID string
	// EventType is the value of the X-GitHub-Event header.
	EventType string
	// State is the current lifecycle stage of the delivery.
	State DeliveryState

	// EnqueuedAt is when the dispatcher handed the delivery to the scheduler.
	EnqueuedAt time.Time
	// StartedAt is when a worker started executing the handler. It is zero for
	// deliveries that never started.
	StartedAt time.Time
	// FinishedAt is when the delivery reached a terminal state. It is zero for
	// deliveries that are still queued or running.
	FinishedAt time.Time

	// Err is the error returned by the handler for failed deliveries, or the
	// reason a delivery was rejected or never started.
	Err error
}

// DeliveryObserver is called each time an asynchronous scheduler accepts,
// transitions, or finishes a delivery. Observers may be called concurrently
// from worker goroutines.
type DeliveryObserver func(delivery DeliveryLifecycle)

// LifecycleScheduler is an asynchronous Scheduler that exposes the lifecycle
// of each delivery and supports graceful shutdown.
type LifecycleScheduler interface {
	Scheduler

	// Shutdown stops the scheduler from accepting new deliveries and waits
	// for deliveries that were already accepted to finish or for ctx to be
	// done. If ctx is done first, deliveries that have not started are marked
	// DeliveryNotStarted and ErrShutdownTimeout is returned.
	Shutdown(ctx context.Context) error

	// DeliveryStatus returns the most recent lifecycle record for a delivery
	// ID. The second return value is false if there is no such record. Records
	// for terminal deliveries are retained up to a bounded history size.
	DeliveryStatus(deliveryID string) (DeliveryLifecycle, bool)

	// Deliveries returns the retained lifecycle records, oldest first. Records
	// for deliveries still queued or running are included.
	Deliveries() []DeliveryLifecycle
}

// Dispatch is a webhook payload and the handler that handles it.
type Dispatch struct {
	Handler EventHandler

	EventType  string
	DeliveryID string
	Payload    []byte
}

// Execute calls the Dispatch's handler with the stored arguments.
func (d Dispatch) Execute(ctx context.Context) error {
	return d.Handler.Handle(ctx, d.EventType, d.DeliveryID, d.Payload)
}

// AsyncErrorCallback is called by an asynchronous scheduler when an event
// handler returns an error or panics. The error from the handler is passed
// directly as the final argument.
//
// The callback is called exactly once for each delivery that was executed.
// It is called after the HTTP response for the delivery has been sent, so
// callbacks must not depend on modifying the response.
//
// If the handler panics, err will be a HandlerPanicError.
type AsyncErrorCallback func(ctx context.Context, d Dispatch, err error)

// DefaultAsyncErrorCallback logs errors.
func DefaultAsyncErrorCallback(ctx context.Context, d Dispatch, err error) {
	defaultAsyncErrorCallback(ctx, d, err)
}

var defaultAsyncErrorCallback = MetricsAsyncErrorCallback(nil)

// MetricsAsyncErrorCallback logs errors and increments an error counter.
func MetricsAsyncErrorCallback(reg metrics.Registry) AsyncErrorCallback {
	return func(ctx context.Context, d Dispatch, err error) {
		zerolog.Ctx(ctx).Error().Err(err).Msg("Unexpected error handling webhook")
		errorCounter(reg, d.EventType).Inc(1)
	}
}

// Scheduler is a strategy for executing event handlers.
//
// The Schedule method takes a Dispatch and executes it by calling the handler
// for the payload. The execution may be asynchronous, but the scheduler must
// create a new context in this case. The dispatcher waits for Schedule to
// return before responding to GitHub, so asynchronous schedulers should only
// return errors that happen during scheduling, not during execution.
//
// Schedule may return ErrCapacityExceeded if it cannot schedule or queue new
// events at the time of the call. It may return ErrShuttingDown if the
// scheduler is shutting down, and ErrDuplicateDelivery if a delivery with the
// same delivery ID is already queued or running.
type Scheduler interface {
	Schedule(ctx context.Context, d Dispatch) error
}

// SchedulerOption configures properties of a scheduler.
type SchedulerOption func(*scheduler)

// WithAsyncErrorCallback sets the error callback for an asynchronous
// scheduler. If not set, the scheduler uses DefaultAsyncErrorCallback.
func WithAsyncErrorCallback(onError AsyncErrorCallback) SchedulerOption {
	return func(s *scheduler) {
		if onError != nil {
			s.onError = onError
		}
	}
}

// WithDeliveryObserver sets an observer that is notified of delivery lifecycle
// transitions. If not set, no observer is called.
func WithDeliveryObserver(observer DeliveryObserver) SchedulerOption {
	return func(s *scheduler) {
		if observer != nil {
			s.observer = observer
		}
	}
}

// WithSchedulingMetrics enables metrics reporting for schedulers.
func WithSchedulingMetrics(r metrics.Registry) SchedulerOption {
	return func(s *scheduler) {
		metrics.NewRegisteredFunctionalGauge(MetricsKeyQueueLength, r, func() int64 {
			s.mu.Lock()
			defer s.mu.Unlock()
			return int64(len(s.queue))
		})
		metrics.NewRegisteredFunctionalGauge(MetricsKeyActiveWorkers, r, func() int64 {
			return atomic.LoadInt64(&s.activeWorkers)
		})

		sample := metrics.NewExpDecaySample(histogramReservoirSize, histogramAlpha)
		s.eventAge = metrics.NewRegisteredHistogram(MetricsKeyEventAge, r, sample)
		s.dropped = metrics.NewRegisteredCounter(MetricsKeyDroppedEvents, r)
	}
}

type queueDispatch struct {
	ctx context.Context
	t   time.Time
	d   Dispatch
	rec *DeliveryLifecycle
	key string
}

// core functionality and options for (async) schedulers
type scheduler struct {
	onError  AsyncErrorCallback
	observer DeliveryObserver

	activeWorkers int64
	queue         chan queueDispatch

	mu            sync.Mutex
	stopping      bool
	abandoned     bool
	pending       int
	drained       chan struct{}
	drainedClosed bool
	queueClosed   bool
	inflight      map[string]struct{}
	active        map[*DeliveryLifecycle]struct{}
	records       map[string]*DeliveryLifecycle
	order         []string

	eventAge metrics.Histogram
	dropped  metrics.Counter
}

func newScheduler() *scheduler {
	return &scheduler{
		onError:  DefaultAsyncErrorCallback,
		drained:  make(chan struct{}),
		inflight: make(map[string]struct{}),
		active:   make(map[*DeliveryLifecycle]struct{}),
		records:  make(map[string]*DeliveryLifecycle),
	}
}

// reserveLocked creates a lifecycle record for a delivery that is about to be
// accepted and reserves its delivery ID. The caller must hold s.mu, and must
// call registerLocked once the delivery is definitely accepted or
// releaseLocked if acceptance fails.
func (s *scheduler) reserveLocked(d Dispatch, now time.Time) *DeliveryLifecycle {
	rec := &DeliveryLifecycle{
		DeliveryID: d.DeliveryID,
		EventType:  d.EventType,
		State:      DeliveryQueued,
		EnqueuedAt: now,
	}
	s.pending++
	s.active[rec] = struct{}{}
	if rec.DeliveryID != "" {
		s.inflight[rec.DeliveryID] = struct{}{}
	}
	return rec
}

// releaseLocked undoes reserveLocked for a delivery that was not accepted.
func (s *scheduler) releaseLocked(rec *DeliveryLifecycle) {
	s.pending--
	delete(s.active, rec)
	if rec.DeliveryID != "" {
		delete(s.inflight, rec.DeliveryID)
	}
	if s.stopping && s.pending == 0 {
		s.closeDrainedLocked()
	}
}

// registerLocked adds an accepted delivery to the inspectable history.
func (s *scheduler) registerLocked(rec *DeliveryLifecycle) {
	s.addHistoryLocked(rec)
}

// addHistoryLocked records a delivery for later inspection. The caller must
// hold s.mu.
func (s *scheduler) addHistoryLocked(rec *DeliveryLifecycle) {
	id := rec.DeliveryID
	if id == "" {
		return
	}
	if _, ok := s.records[id]; !ok {
		s.order = append(s.order, id)
	}
	s.records[id] = rec

	// Evict the oldest finished deliveries once the history is full. Records
	// for in-flight deliveries are retained even if this means the history
	// temporarily exceeds its bound.
	for len(s.order) > defaultDeliveryHistorySize {
		evicted := false
		for i, oldest := range s.order {
			if _, active := s.inflight[oldest]; active {
				continue
			}
			s.order = append(s.order[:i], s.order[i+1:]...)
			delete(s.records, oldest)
			evicted = true
			break
		}
		if !evicted {
			return
		}
	}
}

// reportRejected notifies the observer of a delivery that was not accepted.
// A rejected record is retained for inspection when the delivery ID has no
// existing record, so that a rejection cannot overwrite the lifecycle of an
// earlier delivery with the same ID. Rejected deliveries are never executed.
func (s *scheduler) reportRejected(d Dispatch, err error, now time.Time) {
	rec := &DeliveryLifecycle{
		DeliveryID: d.DeliveryID,
		EventType:  d.EventType,
		State:      DeliveryRejected,
		EnqueuedAt: now,
		FinishedAt: now,
		Err:        err,
	}

	if rec.DeliveryID != "" {
		s.mu.Lock()
		if _, exists := s.records[rec.DeliveryID]; !exists {
			s.addHistoryLocked(rec)
		}
		s.mu.Unlock()
	}

	s.notify(*rec)
}

func (s *scheduler) notify(rec DeliveryLifecycle) {
	if s.observer != nil {
		s.observer(rec)
	}
}

// begin transitions an accepted delivery to the running state. It returns
// false if the scheduler abandoned the delivery before it could start; in that
// case the handler must not be executed.
func (s *scheduler) begin(item queueDispatch) bool {
	now := time.Now()

	s.mu.Lock()
	if s.abandoned {
		// Shutdown reached its deadline before this delivery started. The
		// delivery was already marked DeliveryNotStarted when queued work was
		// abandoned, so there is nothing left to do.
		s.mu.Unlock()
		return false
	}
	item.rec.State = DeliveryRunning
	item.rec.StartedAt = now
	snapshot := *item.rec
	s.mu.Unlock()

	s.notify(snapshot)
	return true
}

// execute runs a delivery's handler and reports the result. Errors and panics
// are reported to the async error callback exactly once, after the HTTP
// response has already been sent by the dispatcher.
func (s *scheduler) execute(ctx context.Context, item queueDispatch) {
	atomic.AddInt64(&s.activeWorkers, 1)
	defer atomic.AddInt64(&s.activeWorkers, -1)

	var err error
	defer func() {
		if r := recover(); r != nil {
			err = HandlerPanicError{
				value: r,
				stack: getStack(1),
			}
		}
		s.finish(ctx, item, err)
	}()

	err = item.d.Execute(ctx)
}

// finish transitions a delivery to its terminal state and releases its
// delivery ID so that a later delivery with the same ID is processed as a new
// event. The caller must have called begin.
func (s *scheduler) finish(ctx context.Context, item queueDispatch, err error) {
	now := time.Now()

	s.mu.Lock()
	s.pending--
	delete(s.active, item.rec)
	if item.key != "" {
		delete(s.inflight, item.key)
	}
	if err != nil {
		item.rec.State = DeliveryFailed
	} else {
		item.rec.State = DeliveryCompleted
	}
	item.rec.Err = err
	item.rec.FinishedAt = now
	snapshot := *item.rec
	if s.stopping && s.pending == 0 {
		s.closeDrainedLocked()
	}
	s.mu.Unlock()

	s.notify(snapshot)
	if err != nil && s.onError != nil {
		s.onError(ctx, item.d, err)
	}
}

// closeDrainedLocked signals waiters that no accepted deliveries remain. The
// caller must hold s.mu.
func (s *scheduler) closeDrainedLocked() {
	if s.queue != nil && !s.queueClosed {
		close(s.queue)
		s.queueClosed = true
	}
	if !s.drainedClosed {
		s.drainedClosed = true
		close(s.drained)
	}
}

// abandonQueued marks accepted deliveries that never started as
// DeliveryNotStarted. Running deliveries are not interrupted; their contexts
// were detached when they were scheduled so they can finish independently.
func (s *scheduler) abandonQueued() {
	now := time.Now()
	events := make([]DeliveryLifecycle, 0)

	s.mu.Lock()
	s.abandoned = true
	for rec := range s.active {
		if rec.State != DeliveryQueued {
			continue
		}
		rec.State = DeliveryNotStarted
		rec.Err = ErrShutdownTimeout
		rec.FinishedAt = now
		if rec.DeliveryID != "" {
			delete(s.inflight, rec.DeliveryID)
		}
		s.pending--
		events = append(events, *rec)
	}
	if s.pending == 0 && s.stopping {
		s.closeDrainedLocked()
	} else if s.queue != nil && !s.queueClosed {
		close(s.queue)
		s.queueClosed = true
	}
	s.mu.Unlock()

	for _, event := range events {
		s.notify(event)
	}
}

// Shutdown stops accepting new deliveries and waits for accepted deliveries
// to finish or for ctx to be done. See LifecycleScheduler.
func (s *scheduler) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.stopping = true
	if s.pending == 0 {
		s.closeDrainedLocked()
		s.mu.Unlock()
		return nil
	}
	drained := s.drained
	s.mu.Unlock()

	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		s.abandonQueued()
		return fmt.Errorf("%w: %w", ErrShutdownTimeout, ctx.Err())
	}
}

// DeliveryStatus returns the most recent lifecycle record for a delivery ID.
func (s *scheduler) DeliveryStatus(deliveryID string) (DeliveryLifecycle, bool) {
	if deliveryID == "" {
		return DeliveryLifecycle{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[deliveryID]
	if !ok {
		return DeliveryLifecycle{}, false
	}
	return *rec, true
}

// Deliveries returns lifecycle records for deliveries known to the scheduler,
// oldest first.
func (s *scheduler) Deliveries() []DeliveryLifecycle {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]DeliveryLifecycle, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.records[id]; ok {
			out = append(out, *rec)
		}
	}
	return out
}

// DefaultScheduler returns a scheduler that executes handlers in the go
// routine of the caller and returns any error.
func DefaultScheduler() Scheduler {
	return &defaultScheduler{}
}

type defaultScheduler struct{}

func (s *defaultScheduler) Schedule(ctx context.Context, d Dispatch) error {
	return d.Execute(ctx)
}

// AsyncScheduler returns a scheduler that executes handlers in new goroutines.
// Goroutines are not reused and there is no limit on the number created.
func AsyncScheduler(opts ...SchedulerOption) LifecycleScheduler {
	s := &asyncScheduler{scheduler: newScheduler()}
	for _, opt := range opts {
		opt(s.scheduler)
	}
	return s
}

type asyncScheduler struct {
	*scheduler
}

func (s *asyncScheduler) Schedule(ctx context.Context, d Dispatch) error {
	now := time.Now()

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		s.reportRejected(d, ErrShuttingDown, now)
		return ErrShuttingDown
	}
	if d.DeliveryID != "" {
		if _, busy := s.inflight[d.DeliveryID]; busy {
			s.mu.Unlock()
			s.reportRejected(d, ErrDuplicateDelivery, now)
			return ErrDuplicateDelivery
		}
	}
	rec := s.reserveLocked(d, now)
	s.registerLocked(rec)
	s.mu.Unlock()

	s.notify(*rec)
	go s.run(context.WithoutCancel(ctx), queueDispatch{
		ctx: context.WithoutCancel(ctx),
		t:   now,
		d:   d,
		rec: rec,
		key: d.DeliveryID,
	})
	return nil
}

func (s *asyncScheduler) run(ctx context.Context, item queueDispatch) {
	if s.eventAge != nil {
		s.eventAge.Update(time.Since(item.t).Milliseconds())
	}
	if !s.begin(item) {
		return
	}
	s.execute(ctx, item)
}

// QueueAsyncScheduler returns a scheduler that executes handlers in a fixed
// number of worker goroutines. If no workers are available, events queue until
// the queue is full.
//
// The returned scheduler also implements LifecycleScheduler so that callers
// can inspect delivery lifecycles and shut down gracefully.
func QueueAsyncScheduler(queueSize int, workers int, opts ...SchedulerOption) LifecycleScheduler {
	if queueSize < 0 {
		panic("QueueAsyncScheduler: queue size must be non-negative")
	}
	if workers < 1 {
		panic("QueueAsyncScheduler: worker count must be positive")
	}

	core := newScheduler()
	core.queue = make(chan queueDispatch, queueSize)
	s := &queueScheduler{scheduler: core}
	for _, opt := range opts {
		opt(s.scheduler)
	}

	for range workers {
		go s.worker()
	}

	return s
}

type queueScheduler struct {
	*scheduler
}

func (s *queueScheduler) worker() {
	for item := range s.queue {
		if s.eventAge != nil {
			s.eventAge.Update(time.Since(item.t).Milliseconds())
		}
		if !s.begin(item) {
			continue
		}
		s.execute(item.ctx, item)
	}
}

func (s *queueScheduler) Schedule(ctx context.Context, d Dispatch) error {
	now := time.Now()

	s.mu.Lock()
	if s.stopping {
		s.mu.Unlock()
		s.reportRejected(d, ErrShuttingDown, now)
		return ErrShuttingDown
	}
	if d.DeliveryID != "" {
		if _, busy := s.inflight[d.DeliveryID]; busy {
			s.mu.Unlock()
			s.reportRejected(d, ErrDuplicateDelivery, now)
			return ErrDuplicateDelivery
		}
	}

	// Reserve the delivery's ID and lifecycle record before handing it to a
	// worker, otherwise a worker could start (and finish) the delivery before
	// its record exists.
	rec := s.reserveLocked(d, now)
	item := queueDispatch{
		ctx: context.WithoutCancel(ctx),
		t:   now,
		d:   d,
		rec: rec,
		key: d.DeliveryID,
	}
	select {
	case s.queue <- item:
		s.registerLocked(rec)
	default:
		s.releaseLocked(rec)
		s.mu.Unlock()
		if s.dropped != nil {
			s.dropped.Inc(1)
		}
		s.reportRejected(d, ErrCapacityExceeded, now)
		return ErrCapacityExceeded
	}
	snapshot := *rec
	s.mu.Unlock()

	s.notify(snapshot)
	return nil
}
