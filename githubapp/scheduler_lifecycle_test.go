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
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const lifecycleTimeout = 2 * time.Second

// RecordingHandler is a handler that records each execution and can block
// until released. It is safe for concurrent use.
type RecordingHandler struct {
	Types []string

	// Started is signaled once per handler invocation. Signals are dropped
	// when the buffer is full, so tests must size it for the executions they
	// expect. The channel is never closed.
	Started chan string

	// Block, if non-nil, blocks every invocation until the channel is closed.
	Block chan struct{}

	// Limit, if positive, restricts the number of concurrent invocations. Any
	// invocation beyond the limit sets overRun.
	Limit int32

	Calls   int32
	active  int32
	overRun int32
	Errors  chan error

	mu   sync.Mutex
	seen []string
}

func (h *RecordingHandler) Handles() []string { return h.Types }

func (h *RecordingHandler) Handle(ctx context.Context, eventType, deliveryID string, payload []byte) error {
	if h.Limit > 0 && atomic.AddInt32(&h.active, 1) > h.Limit {
		atomic.StoreInt32(&h.overRun, 1)
	}
	defer func() {
		if h.Limit > 0 {
			atomic.AddInt32(&h.active, -1)
		}
	}()

	atomic.AddInt32(&h.Calls, 1)
	h.mu.Lock()
	h.seen = append(h.seen, deliveryID)
	h.mu.Unlock()

	if h.Started != nil {
		// Signal without blocking so that extra executions accepted during
		// shutdown cannot deadlock the test.
		select {
		case h.Started <- deliveryID:
		default:
		}
	}
	if h.Block != nil {
		<-h.Block
	}

	var err error
	if h.Errors != nil {
		select {
		case err = <-h.Errors:
		default:
		}
	}
	return err
}

func (h *RecordingHandler) count() int32 {
	return atomic.LoadInt32(&h.Calls)
}

func (h *RecordingHandler) deliveries() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

func waitForDeliveryState(t *testing.T, s LifecycleScheduler, id string, want DeliveryState) DeliveryLifecycle {
	t.Helper()

	deadline := time.Now().Add(lifecycleTimeout)
	for time.Now().Before(deadline) {
		rec, ok := s.DeliveryStatus(id)
		if ok && rec.State == want {
			return rec
		}
		time.Sleep(time.Millisecond)
	}

	rec, ok := s.DeliveryStatus(id)
	t.Fatalf("delivery %q did not reach state %q (last record: %+v, exists: %v)", id, want, rec, ok)
	return DeliveryLifecycle{}
}

func TestAsyncSchedulerDeliveryLifecycle(t *testing.T) {
	t.Run("recordsQueuedThenCompleted", func(t *testing.T) {
		var mu sync.Mutex
		var states []DeliveryState
		observer := func(rec DeliveryLifecycle) {
			mu.Lock()
			defer mu.Unlock()
			states = append(states, rec.State)
		}

		s := AsyncScheduler(WithDeliveryObserver(observer))
		h := &RecordingHandler{Types: []string{"ping"}, Started: make(chan string, 1)}

		if err := s.Schedule(context.Background(), Dispatch{
			Handler:    h,
			EventType:  "ping",
			DeliveryID: "delivery-1",
		}); err != nil {
			t.Fatalf("unexpected error scheduling dispatch: %v", err)
		}

		rec := waitForDeliveryState(t, s, "delivery-1", DeliveryCompleted)
		if rec.StartedAt.IsZero() {
			t.Fatalf("completed delivery has zero StartedAt")
		}
		if rec.FinishedAt.IsZero() {
			t.Fatalf("completed delivery has zero FinishedAt")
		}
		if rec.EventType != "ping" {
			t.Fatalf("unexpected event type: %q", rec.EventType)
		}

		mu.Lock()
		defer mu.Unlock()
		want := []DeliveryState{DeliveryQueued, DeliveryRunning, DeliveryCompleted}
		if len(states) != len(want) {
			t.Fatalf("expected states %v, got %v", want, states)
		}
		for i := range want {
			if states[i] != want[i] {
				t.Fatalf("expected states %v, got %v", want, states)
			}
		}
	})

	t.Run("failedDeliveryReportsErrorOnce", func(t *testing.T) {
		var errCount int32
		cb := func(ctx context.Context, d Dispatch, err error) {
			atomic.AddInt32(&errCount, 1)
		}

		s := AsyncScheduler(WithAsyncErrorCallback(cb))
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 1),
			Errors:  make(chan error, 1),
		}
		h.Errors <- errors.New("handler error")

		if err := s.Schedule(context.Background(), Dispatch{
			Handler:    h,
			EventType:  "ping",
			DeliveryID: "delivery-err",
		}); err != nil {
			t.Fatalf("unexpected error scheduling dispatch: %v", err)
		}

		rec := waitForDeliveryState(t, s, "delivery-err", DeliveryFailed)
		if rec.Err == nil {
			t.Fatalf("failed delivery has no error")
		}
		if got := atomic.LoadInt32(&errCount); got != 1 {
			t.Fatalf("expected exactly one error callback, got %d", got)
		}
	})

	t.Run("panicIsReportedOnce", func(t *testing.T) {
		panicHandler := handlerFunc(func(ctx context.Context, eventType, id string, payload []byte) error {
			panic("boom")
		})
		var errCount int32
		cb := func(ctx context.Context, d Dispatch, err error) {
			atomic.AddInt32(&errCount, 1)
		}
		s := AsyncScheduler(WithAsyncErrorCallback(cb))
		if err := s.Schedule(context.Background(), Dispatch{
			Handler:    panicHandler,
			EventType:  "ping",
			DeliveryID: "delivery-panic",
		}); err != nil {
			t.Fatalf("unexpected error scheduling dispatch: %v", err)
		}
		rec := waitForDeliveryState(t, s, "delivery-panic", DeliveryFailed)
		var panicErr HandlerPanicError
		if !errors.As(rec.Err, &panicErr) {
			t.Fatalf("expected HandlerPanicError, got %v", rec.Err)
		}
		// The callback runs after the record transition; wait for it.
		deadline := time.Now().Add(lifecycleTimeout)
		for atomic.LoadInt32(&errCount) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := atomic.LoadInt32(&errCount); got != 1 {
			t.Fatalf("expected exactly one error callback, got %d", got)
		}
	})

	t.Run("duplicateDeliveryNotExecutedConcurrently", func(t *testing.T) {
		s := AsyncScheduler()
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
			Limit:   1,
		}
		ctx := context.Background()
		d := Dispatch{Handler: h, EventType: "ping", DeliveryID: "delivery-dup"}

		if err := s.Schedule(ctx, d); err != nil {
			t.Fatalf("unexpected error scheduling first dispatch: %v", err)
		}
		<-h.Started // first delivery is now running

		if err := s.Schedule(ctx, d); !errors.Is(err, ErrDuplicateDelivery) {
			t.Fatalf("expected ErrDuplicateDelivery, got: %v", err)
		}
		rec, ok := s.DeliveryStatus("delivery-dup")
		if !ok {
			t.Fatalf("missing record for delivery-dup")
		}
		if rec.State != DeliveryRunning {
			t.Fatalf("original delivery overwritten: %+v", rec)
		}

		close(h.Block)
		waitForDeliveryState(t, s, "delivery-dup", DeliveryCompleted)

		// After the original finishes, the same delivery ID is a new event.
		h.Block = nil
		if err := s.Schedule(ctx, d); err != nil {
			t.Fatalf("unexpected error scheduling repeat dispatch after completion: %v", err)
		}
		select {
		case <-h.Started:
		case <-time.After(lifecycleTimeout):
			t.Fatalf("repeat delivery was not executed after the original completed")
		}
		waitForDeliveryState(t, s, "delivery-dup", DeliveryCompleted)

		if atomic.LoadInt32(&h.overRun) != 0 {
			t.Fatalf("handler observed concurrent execution of the same delivery")
		}
		if got := h.count(); got != 2 {
			t.Fatalf("expected the delivery to execute exactly twice, got %d", got)
		}
	})
}

func TestQueueAsyncSchedulerDeliveryLifecycle(t *testing.T) {
	t.Run("capacityRejectionIsDistinctAndNotExecuted", func(t *testing.T) {
		s := QueueAsyncScheduler(1, 1)
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
		}
		ctx := context.Background()
		first := Dispatch{Handler: h, EventType: "ping", DeliveryID: "accepted"}
		second := Dispatch{Handler: h, EventType: "ping", DeliveryID: "rejected"}

		if err := s.Schedule(ctx, first); err != nil {
			t.Fatalf("unexpected error scheduling first dispatch: %v", err)
		}
		<-h.Started // worker is busy

		// Fill the queue.
		if err := s.Schedule(ctx, Dispatch{Handler: h, EventType: "ping", DeliveryID: "queued"}); err != nil {
			t.Fatalf("unexpected error scheduling queued dispatch: %v", err)
		}

		if err := s.Schedule(ctx, second); !errors.Is(err, ErrCapacityExceeded) {
			t.Fatalf("expected ErrCapacityExceeded, got: %v", err)
		}
		rec, ok := s.DeliveryStatus("rejected")
		if !ok {
			t.Fatalf("missing rejection record for rejected delivery")
		}
		if rec.State != DeliveryRejected {
			t.Fatalf("expected rejected state, got %q", rec.State)
		}
		if !errors.Is(rec.Err, ErrCapacityExceeded) {
			t.Fatalf("expected rejection reason ErrCapacityExceeded, got %v", rec.Err)
		}

		close(h.Block)
		waitForDeliveryState(t, s, "accepted", DeliveryCompleted)
		waitForDeliveryState(t, s, "queued", DeliveryCompleted)

		if got := h.count(); got != 2 {
			t.Fatalf("expected exactly 2 executions, got %d: %v", got, h.deliveries())
		}
		for _, id := range h.deliveries() {
			if id == "rejected" {
				t.Fatalf("rejected delivery was executed")
			}
		}
	})

	t.Run("duplicateDeliveryNotExecutedConcurrently", func(t *testing.T) {
		s := QueueAsyncScheduler(4, 2)
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
		}
		ctx := context.Background()
		d := Dispatch{Handler: h, EventType: "ping", DeliveryID: "delivery-dup"}

		if err := s.Schedule(ctx, d); err != nil {
			t.Fatalf("unexpected error scheduling first dispatch: %v", err)
		}
		<-h.Started

		for i := 0; i < 3; i++ {
			if err := s.Schedule(ctx, d); !errors.Is(err, ErrDuplicateDelivery) {
				t.Fatalf("expected ErrDuplicateDelivery, got: %v", err)
			}
		}

		close(h.Block)
		waitForDeliveryState(t, s, "delivery-dup", DeliveryCompleted)

		h.Block = nil
		if err := s.Schedule(ctx, d); err != nil {
			t.Fatalf("unexpected error scheduling repeat dispatch after completion: %v", err)
		}
		waitForDeliveryState(t, s, "delivery-dup", DeliveryCompleted)

		if got := h.count(); got != 2 {
			t.Fatalf("expected 2 executions (original + repeat), got %d", got)
		}
	})

	t.Run("queuedDeliveryRecordsAreInspectable", func(t *testing.T) {
		s := QueueAsyncScheduler(2, 1)
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
		}

		if err := s.Schedule(context.Background(), Dispatch{Handler: h, EventType: "ping", DeliveryID: "running"}); err != nil {
			t.Fatalf("unexpected error scheduling running dispatch: %v", err)
		}
		<-h.Started
		if err := s.Schedule(context.Background(), Dispatch{Handler: h, EventType: "ping", DeliveryID: "queued"}); err != nil {
			t.Fatalf("unexpected error scheduling queued dispatch: %v", err)
		}

		rec := waitForDeliveryState(t, s, "queued", DeliveryQueued)
		if rec.StartedAt.IsZero() == false {
			t.Fatalf("queued delivery should not have StartedAt: %+v", rec)
		}

		close(h.Block)
		waitForDeliveryState(t, s, "running", DeliveryCompleted)
		waitForDeliveryState(t, s, "queued", DeliveryCompleted)
	})
}

func TestQueueAsyncSchedulerShutdown(t *testing.T) {
	t.Run("drainsAcceptedDeliveries", func(t *testing.T) {
		s := QueueAsyncScheduler(2, 1)
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 2),
			Block:   make(chan struct{}),
		}
		ctx := context.Background()

		for _, id := range []string{"first", "second"} {
			if err := s.Schedule(ctx, Dispatch{Handler: h, EventType: "ping", DeliveryID: id}); err != nil {
				t.Fatalf("unexpected error scheduling %s: %v", id, err)
			}
		}
		<-h.Started // first is running; second is queued

		done := make(chan error, 1)
		go func() {
			done <- s.Shutdown(context.Background())
		}()

		// New deliveries are rejected while shutdown is in progress. Deliveries
		// accepted before the shutdown flag became visible are legitimate and
		// must complete, so track every accepted ID.
		accepted := []string{"first", "second"}
		deadline := time.Now().Add(lifecycleTimeout)
		for i := 0; ; i++ {
			err := s.Schedule(ctx, Dispatch{Handler: h, EventType: "ping", DeliveryID: "late-" + strconv.Itoa(i)})
			if err != nil {
				if !errors.Is(err, ErrShuttingDown) {
					t.Fatalf("expected ErrShuttingDown, got: %v", err)
				}
				break
			}
			accepted = append(accepted, "late-"+strconv.Itoa(i))
			if time.Now().After(deadline) {
				t.Fatalf("scheduler accepted deliveries after Shutdown was called")
			}
			time.Sleep(time.Millisecond)
		}

		close(h.Block)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("Shutdown returned an error after all deliveries completed: %v", err)
			}
		case <-time.After(lifecycleTimeout):
			t.Fatalf("Shutdown did not return after all accepted deliveries completed")
		}

		for _, id := range accepted {
			rec, ok := s.DeliveryStatus(id)
			if !ok || rec.State != DeliveryCompleted {
				t.Fatalf("accepted delivery %q not completed: %+v", id, rec)
			}
		}

		executed := h.deliveries()
		if len(executed) != len(accepted) {
			t.Fatalf("expected %d executions for accepted deliveries, got %d: %v", len(accepted), len(executed), executed)
		}
		seen := make(map[string]bool, len(executed))
		for _, id := range executed {
			seen[id] = true
		}
		for _, id := range accepted {
			if !seen[id] {
				t.Fatalf("accepted delivery %q was not executed", id)
			}
		}
	})

	t.Run("deadlineMarksUnstartedDeliveriesNotStarted", func(t *testing.T) {
		s := QueueAsyncScheduler(2, 1)
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 2),
			Block:   make(chan struct{}),
		}
		ctx := context.Background()

		for _, id := range []string{"running", "queued"} {
			if err := s.Schedule(ctx, Dispatch{Handler: h, EventType: "ping", DeliveryID: id}); err != nil {
				t.Fatalf("unexpected error scheduling %s: %v", id, err)
			}
		}
		<-h.Started

		shutdownCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()

		err := s.Shutdown(shutdownCtx)
		if !errors.Is(err, ErrShutdownTimeout) {
			t.Fatalf("expected ErrShutdownTimeout, got: %v", err)
		}

		rec, ok := s.DeliveryStatus("queued")
		if !ok {
			t.Fatalf("missing record for unstarted delivery")
		}
		if rec.State != DeliveryNotStarted {
			t.Fatalf("expected DeliveryNotStarted, got %q", rec.State)
		}
		if !errors.Is(rec.Err, ErrShutdownTimeout) {
			t.Fatalf("expected ErrShutdownTimeout reason, got %v", rec.Err)
		}
		if rec.StartedAt.IsZero() == false {
			t.Fatalf("unstarted delivery should not have StartedAt: %+v", rec)
		}

		// The running delivery is allowed to finish independently.
		runningBefore, _ := s.DeliveryStatus("running")
		if runningBefore.State != DeliveryRunning {
			t.Fatalf("expected running delivery to remain running, got %q", runningBefore.State)
		}

		close(h.Block)
		rec = waitForDeliveryState(t, s, "running", DeliveryCompleted)

		if got := h.count(); got != 1 {
			t.Fatalf("expected only the running delivery to execute, got %d: %v", got, h.deliveries())
		}
		for _, id := range h.deliveries() {
			if id == "queued" {
				t.Fatalf("abandoned delivery was executed")
			}
		}
	})

	t.Run("shutdownRejectsWithShuttingDownNotCapacity", func(t *testing.T) {
		s := QueueAsyncScheduler(1, 1)
		h := &RecordingHandler{
			Types:   []string{"ping"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
		}

		if err := s.Schedule(context.Background(), Dispatch{Handler: h, EventType: "ping", DeliveryID: "running"}); err != nil {
			t.Fatalf("unexpected error scheduling dispatch: %v", err)
		}
		<-h.Started

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- s.Shutdown(shutdownCtx) }()

		// While shutting down, the queue is empty but still full enough that a
		// non-shutdown rejection would be reported as ErrCapacityExceeded.
		// The scheduler must report ErrShuttingDown instead.
		deadline := time.Now().Add(lifecycleTimeout)
		var err error
		for {
			err = s.Schedule(context.Background(), Dispatch{
				Handler:    h,
				EventType:  "ping",
				DeliveryID: "late",
			})
			if errors.Is(err, ErrShuttingDown) {
				break
			}
			if err != nil && !errors.Is(err, ErrCapacityExceeded) {
				t.Fatalf("unexpected scheduling error while waiting for shutdown: %v", err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("scheduler did not report shutdown while a shutdown was in progress (last error: %v)", err)
			}
			time.Sleep(time.Millisecond)
		}
		if errors.Is(err, ErrCapacityExceeded) {
			t.Fatalf("shutdown rejection must be distinguishable from capacity rejection")
		}

		close(h.Block)
		select {
		case err := <-done:
			_ = err
		case <-time.After(lifecycleTimeout):
			t.Fatalf("Shutdown did not return after its context deadline")
		}
	})

	t.Run("shutdownWithNoWorkReturnsImmediately", func(t *testing.T) {
		s := QueueAsyncScheduler(4, 2)
		ctx, cancel := context.WithTimeout(context.Background(), lifecycleTimeout)
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- s.Shutdown(ctx) }()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("unexpected Shutdown error: %v", err)
			}
		case <-time.After(lifecycleTimeout):
			t.Fatalf("Shutdown blocked with no outstanding deliveries")
		}
	})
}

func TestDispatcherAsyncLifecycleResponses(t *testing.T) {
	t.Run("handlerErrorDoesNotChangeResponseAndReportsOnce", func(t *testing.T) {
		var errCount int32
		h := &RecordingHandler{
			Types:   []string{"pull_request"},
			Started: make(chan string, 1),
			Errors:  make(chan error, 1),
		}
		h.Errors <- errors.New("handler failure")

		s := QueueAsyncScheduler(2, 1, WithAsyncErrorCallback(func(ctx context.Context, d Dispatch, err error) {
			atomic.AddInt32(&errCount, 1)
		}))
		d := NewEventDispatcher([]EventHandler{h}, testHookSecret, WithScheduler(s))

		req := newHookRequest("pull_request", "async-error", true)
		res := httptest.NewRecorder()
		d.ServeHTTP(res, req)

		if res.Code != http.StatusOK {
			t.Fatalf("expected 200 even though the async handler failed, got %d", res.Code)
		}

		rec := waitForDeliveryStateForDispatcher(t, s, "async-error", DeliveryFailed)
		if rec.Err == nil {
			t.Fatalf("failed delivery has no recorded error")
		}

		deadline := time.Now().Add(lifecycleTimeout)
		for atomic.LoadInt32(&errCount) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if got := atomic.LoadInt32(&errCount); got != 1 {
			t.Fatalf("expected exactly one async error callback, got %d", got)
		}
	})

	t.Run("capacityExceededReturnsDistinctStatus", func(t *testing.T) {
		h := &RecordingHandler{
			Types:   []string{"pull_request"},
			Started: make(chan string, 2),
			Block:   make(chan struct{}),
		}
		s := QueueAsyncScheduler(1, 1)
		d := NewEventDispatcher([]EventHandler{h}, testHookSecret, WithScheduler(s))

		first := newHookRequest("pull_request", "first", true)
		res := httptest.NewRecorder()
		d.ServeHTTP(res, first)
		if res.Code != http.StatusOK {
			t.Fatalf("expected 200 for accepted request, got %d", res.Code)
		}
		<-h.Started

		// Fill the single queue slot; the worker is blocked with the first.
		queued := newHookRequest("pull_request", "queued", true)
		resq := httptest.NewRecorder()
		d.ServeHTTP(resq, queued)
		if resq.Code != http.StatusOK {
			t.Fatalf("expected 200 for queued request, got %d", resq.Code)
		}

		second := newHookRequest("pull_request", "over-capacity", true)
		res2 := httptest.NewRecorder()
		d.ServeHTTP(res2, second)

		if res2.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 for over-capacity, got %d", res2.Code)
		}
		if rec, ok := s.DeliveryStatus("over-capacity"); !ok || rec.State != DeliveryRejected {
			t.Fatalf("expected a rejected record for the over-capacity delivery, got %+v (exists: %v)", rec, ok)
		}

		close(h.Block)
		waitForDeliveryStateForDispatcher(t, s, "first", DeliveryCompleted)
		waitForDeliveryStateForDispatcher(t, s, "queued", DeliveryCompleted)
	})

	t.Run("shuttingDownReturnsServiceUnavailable", func(t *testing.T) {
		h := &RecordingHandler{
			Types:   []string{"pull_request"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
		}
		s := QueueAsyncScheduler(4, 1)
		d := NewEventDispatcher([]EventHandler{h}, testHookSecret, WithScheduler(s))

		first := newHookRequest("pull_request", "first-shutdown", true)
		res := httptest.NewRecorder()
		d.ServeHTTP(res, first)
		<-h.Started

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- s.Shutdown(shutdownCtx) }()

		// Wait for shutdown to be observable.
		deadline := time.Now().Add(lifecycleTimeout)
		for {
			req := newHookRequest("pull_request", "during-shutdown", true)
			rec := httptest.NewRecorder()
			d.ServeHTTP(rec, req)
			if rec.Code == http.StatusServiceUnavailable {
				if rec.Body.String() != "Dispatcher is shutting down\n" {
					t.Fatalf("unexpected shutdown body: %q", rec.Body.String())
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("dispatcher did not report shutdown status during shutdown")
			}
			time.Sleep(time.Millisecond)
		}

		close(h.Block)
		select {
		case err := <-done:
			_ = err
		case <-time.After(lifecycleTimeout):
			t.Fatalf("Shutdown did not return after its context deadline")
		}
	})

	t.Run("duplicateDeliveryReturnsConflictAndIsNotExecutedTwice", func(t *testing.T) {
		h := &RecordingHandler{
			Types:   []string{"pull_request"},
			Started: make(chan string, 1),
			Block:   make(chan struct{}),
		}
		s := QueueAsyncScheduler(4, 2)
		d := NewEventDispatcher([]EventHandler{h}, testHookSecret, WithScheduler(s))

		first := newHookRequest("pull_request", "dup-delivery", true)
		res := httptest.NewRecorder()
		d.ServeHTTP(res, first)
		<-h.Started

		duplicate := newHookRequest("pull_request", "dup-delivery", true)
		res2 := httptest.NewRecorder()
		d.ServeHTTP(res2, duplicate)
		if res2.Code != http.StatusConflict {
			t.Fatalf("expected 409 for duplicate delivery, got %d: %s", res2.Code, res2.Body.String())
		}

		close(h.Block)
		waitForDeliveryStateForDispatcher(t, s, "dup-delivery", DeliveryCompleted)

		if got := h.count(); got != 1 {
			t.Fatalf("duplicate delivery executed: %d calls", got)
		}
	})

	t.Run("synchronousSchedulerSemanticsUnchanged", func(t *testing.T) {
		tests := []struct {
			name         string
			event        string
			handlerErr   error
			responseCode int
		}{
			{name: "handlerErrorIs500", event: "pull_request", handlerErr: errors.New("boom"), responseCode: http.StatusInternalServerError},
			{name: "unregisteredEventIs202", event: "issue_comment", responseCode: http.StatusAccepted},
			{name: "pingIs200", event: "ping", responseCode: http.StatusOK},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				h := &RecordingHandler{Types: []string{"pull_request"}}
				if test.handlerErr != nil {
					h.Errors = make(chan error, 1)
					h.Errors <- test.handlerErr
				}
				d := NewEventDispatcher([]EventHandler{h}, testHookSecret, WithScheduler(DefaultScheduler()))

				req := newHookRequest(test.event, test.name, true)
				res := httptest.NewRecorder()
				d.ServeHTTP(res, req)

				if res.Code != test.responseCode {
					t.Fatalf("expected %d, got %d", test.responseCode, res.Code)
				}
			})
		}
	})
}

func waitForDeliveryStateForDispatcher(t *testing.T, s LifecycleScheduler, id string, want DeliveryState) DeliveryLifecycle {
	t.Helper()
	return waitForDeliveryState(t, s, id, want)
}

type handlerFunc func(context.Context, string, string, []byte) error

func (f handlerFunc) Handles() []string { return []string{"ping"} }

func (f handlerFunc) Handle(ctx context.Context, eventType, deliveryID string, payload []byte) error {
	return f(ctx, eventType, deliveryID, payload)
}
