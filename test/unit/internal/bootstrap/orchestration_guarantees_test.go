package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eventadapter "github.com/NARUBROWN/spine/contract/event"
	adapter "github.com/NARUBROWN/spine/contract/http"
	"github.com/NARUBROWN/spine/core"
	"github.com/NARUBROWN/spine/internal/event/consumer"
	"github.com/NARUBROWN/spine/pkg/boot"
)

// 이 파일은 부트스트랩 시작/종료 편성의 예측 가능한 동작을
// 요구사항별로 고정하는 추가 회귀 테스트입니다. 모든 픽스처는
// 다른 테스트 파일과 식별자 충돌을 피하도록 guarantee 접두사를 사용합니다.

// guaranteeOrderRecorder는 여러 정리 콜백이 기록하는 전역 순서를 보호합니다.
type guaranteeOrderRecorder struct {
	mu    sync.Mutex
	order []string
}

func (r *guaranteeOrderRecorder) record(step string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.order = append(r.order, step)
}

func (r *guaranteeOrderRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.order...)
}

type guaranteeOrderedTransport struct {
	id    string
	rec   *guaranteeOrderRecorder
	inits atomic.Int32
	stops atomic.Int32
}

func (t *guaranteeOrderedTransport) Init(core.Container) error {
	t.inits.Add(1)
	return nil
}
func (t *guaranteeOrderedTransport) Start() error { return nil }
func (t *guaranteeOrderedTransport) Stop(context.Context) error {
	t.stops.Add(1)
	t.rec.record("transport-" + t.id + "-stop")
	return nil
}

type guaranteeOrderedPublisher struct {
	rec    *guaranteeOrderRecorder
	closes atomic.Int32
}

func (*guaranteeOrderedPublisher) Publish(context.Context, eventadapter.Message) error { return nil }
func (p *guaranteeOrderedPublisher) Close(context.Context) error {
	p.closes.Add(1)
	p.rec.record("publisher-close")
	return nil
}

func guaranteeReserveTCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve tcp address: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release reserved tcp address: %v", err)
	}
	return address
}

func guaranteeWaitTCPReady(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", address, 20*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("tcp listener %s never became ready", address)
}

// TestGuarantee_PartialPrepareFailureReclaimsInReverseOrderAndPreservesCause는
// 준비 단계에서 소비자 워밍업이 실패했을 때 이미 초기화된 전송/발행기를
// 역순으로 회수하고 RunContext가 원인 오류를 그대로 보존하는지 검증합니다.
func TestGuarantee_PartialPrepareFailureReclaimsInReverseOrderAndPreservesCause(t *testing.T) {
	warmupCause := errors.New("guarantee consumer warm-up cause")
	recorder := &guaranteeOrderRecorder{}
	first := &guaranteeOrderedTransport{id: "1", rec: recorder}
	second := &guaranteeOrderedTransport{id: "2", rec: recorder}
	publisher := &guaranteeOrderedPublisher{rec: recorder}
	address := guaranteeReserveTCPAddress(t)

	registry := consumer.NewRegistry()
	if err := registry.Register("guarantee-orders", (*testController).Consume); err != nil {
		t.Fatalf("register consumer: %v", err)
	}
	factory := eventFactoryStub{
		consume: true,
		publish: true,
		reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
			return nil, warmupCause
		},
		publisher: func(context.Context) (eventadapter.Publisher, error) { return publisher, nil },
	}
	config := Config{
		Address:            address,
		HTTP:               &boot.HTTPOptions{},
		HTTPAdapterFactory: testHTTPFactory{},
		Constructors:       []any{func() *testController { return &testController{} }},
		CustomTransports:   []core.CustomTransport{first, second},
		ConsumerRegistry:   registry,
		EventAdapters: []EventAdapterBinding{{
			Name:    "guarantee-events",
			Factory: factory,
			Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{
				InitialDelay: time.Millisecond,
				MaxDelay:     time.Millisecond,
				Multiplier:   1,
				MaxAttempts:  1,
			}},
		}},
		ShutdownTimeout: 5 * time.Second,
	}

	runErr := RunContext(context.Background(), config)
	if runErr == nil {
		t.Fatal("expected prepare failure to abort RunContext")
	}
	if !errors.Is(runErr, warmupCause) {
		t.Fatalf("RunContext must preserve the original failure cause: %v", runErr)
	}
	if !strings.Contains(runErr.Error(), "guarantee-events consumer validation failed") {
		t.Fatalf("unexpected wrapped failure: %v", runErr)
	}

	wantOrder := []string{"transport-2-stop", "transport-1-stop", "publisher-close"}
	if got := recorder.snapshot(); strings.Join(got, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("reverse reclamation order = %v, want %v", got, wantOrder)
	}
	if first.inits.Load() != 1 || first.stops.Load() != 1 ||
		second.inits.Load() != 1 || second.stops.Load() != 1 {
		t.Fatalf("transports must init/stop exactly once: first=%d/%d second=%d/%d",
			first.inits.Load(), first.stops.Load(), second.inits.Load(), second.stops.Load())
	}
	if publisher.closes.Load() != 1 {
		t.Fatalf("publisher close calls = %d, want 1", publisher.closes.Load())
	}

	// 실패한 준비가 HTTP 리스너까지 열리지 않았음을 주소가 비어 있음으로 확인합니다.
	if conn, dialErr := net.DialTimeout("tcp", address, 50*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatal("HTTP listener was exposed despite consumer warm-up failure")
	}
}

// guaranteeBarrierTransport는 Stop이 시작된 뒤 릴리스 채널을 기다려
// 동시 Close 호출자들이 정리 완료를 기다리는 모양을 만듭니다.
type guaranteeBarrierTransport struct {
	started   chan struct{}
	release   chan struct{}
	stopCalls atomic.Int32
	once      sync.Once
}

func newGuaranteeBarrierTransport() *guaranteeBarrierTransport {
	return &guaranteeBarrierTransport{started: make(chan struct{}), release: make(chan struct{})}
}
func (*guaranteeBarrierTransport) Init(core.Container) error { return nil }
func (*guaranteeBarrierTransport) Start() error              { return nil }
func (t *guaranteeBarrierTransport) Stop(ctx context.Context) error {
	if t.stopCalls.Add(1) == 1 {
		t.once.Do(func() { close(t.started) })
	}
	select {
	case <-t.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestGuarantee_ConcurrentCloseExecutesOnceAndSharesResult는 여러 호출자가
// 동시에 Close를 호출해도 정리가 한 번만 실행되고 모든 호출자가 동일한
// 정리 결과를 받는지 검증합니다.
func TestGuarantee_ConcurrentCloseExecutesOnceAndSharesResult(t *testing.T) {
	cleanupCause := errors.New("guarantee shared cleanup result")
	barrier := newGuaranteeBarrierTransport()
	prepared, err := Prepare(context.Background(), Config{
		CustomTransports: []core.CustomTransport{barrier},
		ShutdownTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	var publisherCalls atomic.Int32
	prepared.publishers = append(prepared.publishers, publisherCloser{
		name: "guarantee-shared",
		close: func(context.Context) error {
			publisherCalls.Add(1)
			return cleanupCause
		},
	})

	const callers = 32
	var wg sync.WaitGroup
	var completed atomic.Int32
	results := make([]error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			results[index] = prepared.Close(context.Background())
			completed.Add(1)
		}(i)
	}

	select {
	case <-barrier.started:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup Stop did not start")
	}
	// 정리 콜백이 막힌 동안에는 어떤 Close 호출자도 반환하면 안 됩니다.
	time.Sleep(100 * time.Millisecond)
	if got := completed.Load(); got != 0 {
		t.Fatalf("Close callers returned before cleanup finished: %d completed", got)
	}

	close(barrier.release)
	waitDone := make(chan struct{})
	go func() { wg.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent Close callers did not return")
	}

	if barrier.stopCalls.Load() != 1 {
		t.Fatalf("barrier Stop calls = %d, want exactly 1", barrier.stopCalls.Load())
	}
	if publisherCalls.Load() != 1 {
		t.Fatalf("publisher close calls = %d, want exactly 1", publisherCalls.Load())
	}
	if results[0] == nil || !errors.Is(results[0], cleanupCause) {
		t.Fatalf("shared Close result = %v, want wrapped %v", results[0], cleanupCause)
	}
	for i, result := range results {
		if result != results[0] {
			t.Fatalf("Close result[%d] = %v differs from shared result %v", i, result, results[0])
		}
	}

	// 종료 후 다시 호출해도 같은 결과를 받고 정리 횟수가 늘지 않습니다.
	if again := prepared.Close(context.Background()); again != results[0] {
		t.Fatalf("subsequent Close result changed: %v vs %v", again, results[0])
	}
	if barrier.stopCalls.Load() != 1 || publisherCalls.Load() != 1 {
		t.Fatal("idempotent Close ran cleanup again")
	}
}

// TestGuarantee_PanicInCleanupDoesNotSkipRemainingResources는 정리 콜백의
// 패닉이 이후 훅/자원 회수를 막지 않고 패닉 원인이 Close 결과에 보존되는지
// 검증합니다.
func TestGuarantee_PanicInCleanupDoesNotSkipRemainingResources(t *testing.T) {
	recorder := &guaranteeOrderRecorder{}
	panickingTransport := &guaranteePanicTransport{rec: recorder}

	var hookCalls atomic.Int32
	config := Config{
		CustomTransports: []core.CustomTransport{panickingTransport},
		ShutdownHooks: []any{
			func(context.Context) error {
				hookCalls.Add(1)
				recorder.record("hook-0")
				panic("guarantee hook panic")
			},
			func(context.Context) error {
				hookCalls.Add(1)
				recorder.record("hook-1")
				return nil
			},
		},
		ShutdownTimeout: 5 * time.Second,
	}
	prepared, err := Prepare(context.Background(), config)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	prepared.publishers = append(prepared.publishers, publisherCloser{
		name:  "guarantee-after-panic",
		close: func(context.Context) error { recorder.record("publisher-after"); return nil },
	})

	err = prepared.Close(context.Background())
	if err == nil {
		t.Fatal("Close must report recovered cleanup panics")
	}
	message := err.Error()
	if !strings.Contains(message, "guarantee transport panic") ||
		!strings.Contains(message, "guarantee hook panic") {
		t.Fatalf("panic causes must be preserved in Close result: %v", err)
	}

	wantOrder := []string{"transport-stop", "hook-0", "hook-1", "publisher-after"}
	if got := recorder.snapshot(); strings.Join(got, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("cleanup order after panics = %v, want %v", got, wantOrder)
	}
	if panickingTransport.stops.Load() != 1 || hookCalls.Load() != 2 {
		t.Fatalf("cleanup callbacks must run once: transport stops=%d hook calls=%d",
			panickingTransport.stops.Load(), hookCalls.Load())
	}

	if again := prepared.Close(context.Background()); again != err {
		t.Fatalf("Close result must stay identical after completion: %v vs %v", again, err)
	}
	if got := recorder.snapshot(); strings.Join(got, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("second Close must not run cleanup again: %v", got)
	}
}

type guaranteePanicTransport struct {
	rec   *guaranteeOrderRecorder
	stops atomic.Int32
}

func (*guaranteePanicTransport) Init(core.Container) error { return nil }
func (*guaranteePanicTransport) Start() error              { return nil }
func (t *guaranteePanicTransport) Stop(context.Context) error {
	t.stops.Add(1)
	t.rec.record("transport-stop")
	panic("guarantee transport panic")
}

// guaranteeImmediateErrorReader는 준비된 Reader의 첫 Read가 즉시 실패하고,
// 재연결을 위한 재생성에서 영구 오류를 반환하게 합니다.
type guaranteeImmediateErrorReader struct {
	closes atomic.Int32
}

func (*guaranteeImmediateErrorReader) Read(context.Context) (eventadapter.Delivery, error) {
	return nil, errors.New("guarantee retained reader read failed")
}
func (r *guaranteeImmediateErrorReader) Close(context.Context) error {
	r.closes.Add(1)
	return nil
}

// TestGuarantee_ConsumerFatalErrorSurvivesDoneRace는 실제 consumer.Runtime이
// 치명적 오류를 기록하고 Done을 닫는 동시에 부트스트랩 전파 경로가 오류를
// RunContext로 전달하는지 끝에서 끝으로 검증합니다.
func TestGuarantee_ConsumerFatalErrorSurvivesDoneRace(t *testing.T) {
	retained := &guaranteeImmediateErrorReader{}
	permanentCause := fmt.Errorf("guarantee rebuild permanent: %w", eventadapter.ErrInvalidAdapter)
	var builds atomic.Int32
	factory := eventFactoryStub{
		consume: true,
		reader: func(context.Context, eventadapter.Subscription) (eventadapter.Reader, error) {
			if builds.Add(1) == 1 {
				return retained, nil
			}
			return nil, permanentCause
		},
	}

	registry := consumer.NewRegistry()
	if err := registry.Register("guarantee-fatal", (*testController).Consume); err != nil {
		t.Fatalf("register consumer: %v", err)
	}
	config := Config{
		Constructors:     []any{func() *testController { return &testController{} }},
		ConsumerRegistry: registry,
		EventAdapters: []EventAdapterBinding{{
			Name:    "guarantee-fatal-events",
			Factory: factory,
			Options: boot.EventOptions{ConsumerRetry: boot.ConsumerRetryOptions{
				InitialDelay: time.Millisecond,
				MaxDelay:     time.Millisecond,
				Multiplier:   1,
				MaxAttempts:  1,
			}},
		}},
		ShutdownTimeout: 5 * time.Second,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runDone := make(chan error, 1)
	go func() { runDone <- RunContext(ctx, config) }()

	select {
	case err := <-runDone:
		if err == nil {
			t.Fatal("consumer fatal error must make RunContext return an error")
		}
		if !errors.Is(err, eventadapter.ErrInvalidAdapter) {
			t.Fatalf("consumer fatal cause was lost: %v", err)
		}
		if !strings.Contains(err.Error(), "guarantee-fatal-events consumer runtime error") {
			t.Fatalf("error was not forwarded through the unified channel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunContext did not return after the consumer fatal error")
	}

	if retained.closes.Load() != 1 {
		t.Fatalf("prepared reader close calls = %d, want 1", retained.closes.Load())
	}
}

// TestGuarantee_HTTPPortReusableAfterShutdown은 정상 취소 뒤 HTTP 리스너가
// 포트를 해제하고 같은 주소를 다시 바인딩할 수 있는지 검증합니다.
func TestGuarantee_HTTPPortReusableAfterShutdown(t *testing.T) {
	address := guaranteeReserveTCPAddress(t)

	runCycle := func(t *testing.T, cycle int) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runDone := make(chan error, 1)
		go func() {
			runDone <- RunContext(ctx, Config{
				Address:                address,
				HTTP:                   &boot.HTTPOptions{},
				HTTPAdapterFactory:     testHTTPFactory{},
				EnableGracefulShutdown: true,
				ShutdownTimeout:        5 * time.Second,
			})
		}()

		guaranteeWaitTCPReady(t, address)
		client := &http.Client{Timeout: 2 * time.Second}
		response, err := client.Get("http://" + address + "/guarantee-health")
		if err != nil {
			t.Fatalf("cycle %d: HTTP request failed while serving: %v", cycle, err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusNoContent {
			t.Fatalf("cycle %d: status = %d, want %d", cycle, response.StatusCode, http.StatusNoContent)
		}

		cancel()
		select {
		case err := <-runDone:
			if err != nil {
				t.Fatalf("cycle %d: cancellation must be a clean exit: %v", cycle, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("cycle %d: RunContext did not return after cancellation", cycle)
		}

		// RunContext가 반환한 뒤에는 같은 주소를 즉시 다시 리슨할 수 있어야 합니다.
		reused, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatalf("cycle %d: address %s not reusable after shutdown: %v", cycle, address, err)
		}
		if err := reused.Close(); err != nil {
			t.Fatalf("cycle %d: close reused listener: %v", cycle, err)
		}
	}

	runCycle(t, 1)
	// 동일 주소로 두 번째 전체 시작/종료 주기를 실행해 프레임워크 차원의
	// 포트 재사용을 한 번 더 확인합니다.
	runCycle(t, 2)
}

// guaranteePanicStopAcceptingAdapter는 StopAccepting에서 패닉하는 어댑터입니다.
type guaranteePanicStopAcceptingAdapter struct {
	shutdowns atomic.Int32
}

func (a *guaranteePanicStopAcceptingAdapter) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
}
func (*guaranteePanicStopAcceptingAdapter) StopAccepting() {
	panic("guarantee StopAccepting panic")
}
func (*guaranteePanicStopAcceptingAdapter) Serve(net.Listener, ...adapter.ServeOption) error {
	return nil
}
func (a *guaranteePanicStopAcceptingAdapter) Shutdown(context.Context) error {
	a.shutdowns.Add(1)
	return nil
}

// TestGuarantee_CloseSurvivesStopAcceptingPanic는 Close 진입부의
// StopAccepting 패닉이 정리 시작과 완료를 막지 않고, 이후 Shutdown/Transport
// 정리가 실행되며 Close가 결과를 반환하는지 검증합니다.
func TestGuarantee_CloseSurvivesStopAcceptingPanic(t *testing.T) {
	adapterInstance := &guaranteePanicStopAcceptingAdapter{}
	transport := &testTransport{}
	factory := &configurableFactory{
		capabilities: adapter.Capabilities{ContractVersion: adapter.ContractVersion, NetHTTPHandler: true},
		newAdapter: func(adapter.Config) (adapter.HTTPAdapter, error) {
			return adapterInstance, nil
		},
	}
	prepared, err := Prepare(context.Background(), Config{
		HTTP:               &boot.HTTPOptions{},
		HTTPAdapterFactory: factory,
		CustomTransports:   []core.CustomTransport{transport},
		ShutdownTimeout:    5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	result := make(chan error, 1)
	go func() { result <- prepared.Close(context.Background()) }()
	var closeErr error
	select {
	case closeErr = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked after StopAccepting panic")
	}
	if closeErr == nil || !strings.Contains(closeErr.Error(), "guarantee StopAccepting panic") {
		t.Fatalf("Close must report the StopAccepting panic and keep the result: %v", closeErr)
	}
	if adapterInstance.shutdowns.Load() != 1 {
		t.Fatalf("HTTP Shutdown calls = %d, want 1", adapterInstance.shutdowns.Load())
	}
	if transport.stopCalls.Load() != 1 {
		t.Fatalf("transport Stop calls = %d, want 1", transport.stopCalls.Load())
	}
	if again := prepared.Close(context.Background()); again != closeErr {
		t.Fatalf("second Close result changed: %v vs %v", again, closeErr)
	}
	if adapterInstance.shutdowns.Load() != 1 || transport.stopCalls.Load() != 1 {
		t.Fatal("repeated Close must not rerun cleanup")
	}
}
