package scanner

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/ilyxenc/rattle/internal/config"
	"github.com/ilyxenc/rattle/internal/loganalyzer"
	"github.com/ilyxenc/rattle/internal/logger"
	"github.com/ilyxenc/rattle/internal/models"
	"github.com/ilyxenc/rattle/internal/rules"
	"github.com/ilyxenc/rattle/internal/telegram"
	"go.uber.org/zap"
)

// --- Test fakes -------------------------------------------------------------

// fakeDocker is an in-memory DockerClient: it serves a fixed set of running
// containers, replays scripted log lines per container and accepts injected
// lifecycle events
type fakeDocker struct {
	mu         sync.Mutex
	containers []container.Summary
	lines      map[string][]string // container ID -> log lines emitted on each stream
	eventsCh   chan events.Message
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		lines:    make(map[string][]string),
		eventsCh: make(chan events.Message, 100),
	}
}

func (f *fakeDocker) addContainer(id, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers = append(f.containers, container.Summary{
		ID:    id,
		Names: []string{"/" + name},
		Image: name + ":latest",
	})
}

func (f *fakeDocker) setLines(id string, lines ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lines[id] = lines
}

func (f *fakeDocker) ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]container.Summary(nil), f.containers...), nil
}

func (f *fakeDocker) Events(ctx context.Context, options events.ListOptions) (<-chan events.Message, <-chan error) {
	return f.eventsCh, make(chan error)
}

func (f *fakeDocker) ContainerLogs(ctx context.Context, id string, options container.LogsOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	lines := append([]string(nil), f.lines[id]...)
	f.mu.Unlock()

	pr, pw := io.Pipe()
	go func() {
		if len(lines) > 0 {
			// Frame the lines the same way the Docker daemon multiplexes streams
			w := stdcopy.NewStdWriter(pw, stdcopy.Stdout)
			_, _ = io.Copy(w, strings.NewReader(strings.Join(lines, "\n")+"\n"))
		}
		// Keep the stream open (Follow mode) until the scanner is cancelled
		<-ctx.Done()
		_ = pw.Close()
	}()
	return pr, nil
}

// notifyStub captures notifications instead of sending them to Telegram
type notifyStub struct {
	mu   sync.Mutex
	msgs []string
}

func (n *notifyStub) send(msg string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.msgs = append(n.msgs, msg)
}

func (n *notifyStub) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.msgs)
}

func (n *notifyStub) countContaining(sub string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, m := range n.msgs {
		if strings.Contains(m, sub) {
			c++
		}
	}
	return c
}

// --- Helpers ----------------------------------------------------------------

func TestMain(m *testing.M) {
	logger.Log = zap.NewNop().Sugar()
	config.Cfg = &config.Config{}
	os.Exit(m.Run())
}

func setupTest(t *testing.T) *notifyStub {
	t.Helper()

	stub := &notifyStub{}
	oldSender := telegram.Sender
	telegram.Sender = stub.send
	t.Cleanup(func() { telegram.Sender = oldSender })

	return stub
}

// mutableSource is a thread-safe rules source whose data tests can change on
// the fly, simulating admin rule edits
type mutableSource struct {
	mu   sync.Mutex
	data rules.Data
	err  error
}

func (s *mutableSource) source() rules.SourceFunc {
	return func() (rules.Data, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.err != nil {
			return rules.Data{}, s.err
		}
		return s.data, nil
	}
}

func (s *mutableSource) set(data rules.Data) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = data
	s.err = nil
}

func (s *mutableSource) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func baseRuleData() rules.Data {
	return rules.Data{
		Mode: models.Blacklist,
		Logs: []models.LogExclusion{
			{Pattern: `(?i)\berror\b`, MatchType: models.MatchTypeInclude, EventType: models.EventTypeError},
		},
	}
}

func reloadRules(t *testing.T, src *mutableSource) *rules.Snapshot {
	t.Helper()
	before := rules.DefaultStore().Current()
	if err := rules.DefaultStore().Reload(src.source()); err != nil {
		t.Fatalf("rules reload failed: %v", err)
	}
	after := rules.DefaultStore().Current()
	if after == nil {
		t.Fatal("no rules snapshot committed")
	}
	if before != nil && after == before {
		t.Log("warning: reload did not produce a new snapshot")
	}
	return after
}

func scannerCount(m *LogScanManager) int {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return len(m.Scanners)
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v: %s", timeout, msg)
}

// --- Tests ------------------------------------------------------------------

// TestRuleChangeTakesEffect covers the normal path: after an admin adds or
// deletes container/log rules, the scanner applies the new committed snapshot
// to both container scanning decisions and log line matching
func TestRuleChangeTakesEffect(t *testing.T) {
	setupTest(t)

	src := &mutableSource{}
	src.set(baseRuleData())
	reloadRules(t, src)

	fake := newFakeDocker()
	fake.addContainer("aaaaaaaaaaaa", "app")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := NewLogScanManager(ctx, fake)
	if err := m.StartAll(); err != nil {
		t.Fatalf("StartAll failed: %v", err)
	}
	defer m.StopAll()

	if got := scannerCount(m); got != 1 {
		t.Fatalf("expected 1 active scanner, got %d", got)
	}

	// Admin adds a container rule: blacklist "app" → scanner must stop
	data := baseRuleData()
	data.Containers = []models.Container{{Type: models.ContainerName, Value: "app", Mode: models.Blacklist}}
	src.set(data)
	reloadRules(t, src)
	m.Reconcile()

	if got := scannerCount(m); got != 0 {
		t.Fatalf("scanner for blacklisted container should be stopped, got %d active", got)
	}

	// Admin deletes the rule again → container must be picked up again
	src.set(baseRuleData())
	reloadRules(t, src)
	m.Reconcile()

	if got := scannerCount(m); got != 1 {
		t.Fatalf("scanner should restart after rule removal, got %d active", got)
	}

	// Log rules: "ERROR" lines match with the base rules
	if got := loganalyzer.DetectEventType("ERROR disk full"); got != models.EventTypeError {
		t.Fatalf("expected error match, got %q", got)
	}

	// Admin adds an exclusion pattern → the same line no longer hits
	data = baseRuleData()
	data.Logs = append(data.Logs, models.LogExclusion{Pattern: `(?i)disk`, MatchType: models.MatchTypeExclude})
	src.set(data)
	reloadRules(t, src)

	if got := loganalyzer.DetectEventType("ERROR disk full"); got != "" {
		t.Fatalf("excluded line should not match after reload, got %q", got)
	}
	// Other error lines still match
	if got := loganalyzer.DetectEventType("ERROR out of memory"); got != models.EventTypeError {
		t.Fatalf("non-excluded error line should still match, got %q", got)
	}
}

// TestReloadFailureKeepsScanning covers the fallback path: when a reload
// fails, the scanner keeps deciding by the last committed snapshot and never
// falls into an empty rule state
func TestReloadFailureKeepsScanning(t *testing.T) {
	setupTest(t)

	src := &mutableSource{}
	src.set(baseRuleData())
	reloadRules(t, src)

	fake := newFakeDocker()
	fake.addContainer("bbbbbbbbbbbb", "web")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := NewLogScanManager(ctx, fake)
	if err := m.StartAll(); err != nil {
		t.Fatalf("StartAll failed: %v", err)
	}
	defer m.StopAll()

	if got := scannerCount(m); got != 1 {
		t.Fatalf("expected 1 active scanner, got %d", got)
	}

	// The rule source starts failing (e.g. database down)
	src.fail(errors.New("database unreachable"))

	before := rules.DefaultStore().Current()
	if err := rules.DefaultStore().Reload(src.source()); err == nil {
		t.Fatal("expected reload to fail")
	}
	after := rules.DefaultStore().Current()

	if after != before {
		t.Fatal("failed reload must keep the previous snapshot")
	}
	if after == nil {
		t.Fatal("scanner must never end up with an empty rule state")
	}

	// Decisions are unchanged: container still scanned, log lines still match
	m.Reconcile()
	if got := scannerCount(m); got != 1 {
		t.Fatalf("failed reload must not change scanning decisions, got %d active scanners", got)
	}
	if got := loganalyzer.DetectEventType("ERROR still matching"); got != models.EventTypeError {
		t.Fatalf("last good rules should still apply, got %q", got)
	}
}

// TestShutdownRacesWithReload covers shutdown cleanliness: while rule reloads
// and reconciles are in flight, StopAll must finish in bounded time, start no
// new scanners, send no further notifications afterwards, and be safe to call
// repeatedly
func TestShutdownRacesWithReload(t *testing.T) {
	stub := setupTest(t)

	src := &mutableSource{}
	src.set(baseRuleData())
	reloadRules(t, src)

	fake := newFakeDocker()
	fake.addContainer("ccccccccccc1", "one")
	fake.addContainer("ccccccccccc2", "two")
	fake.addContainer("ccccccccccc3", "three")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := NewLogScanManager(ctx, fake)
	if err := m.StartAll(); err != nil {
		t.Fatalf("StartAll failed: %v", err)
	}

	if got := scannerCount(m); got != 3 {
		t.Fatalf("expected 3 active scanners, got %d", got)
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Goroutine 1: hammer rule reloads (alternating rule sets) + reconcile
	wg.Add(1)
	go func() {
		defer wg.Done()
		alternate := baseRuleData()
		alternate.Containers = []models.Container{{Type: models.ContainerName, Value: "one", Mode: models.Blacklist}}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if i%2 == 0 {
				src.set(baseRuleData())
			} else {
				src.set(alternate)
			}
			if err := rules.DefaultStore().Reload(src.source()); err == nil {
				m.Reconcile()
			}
		}
	}()

	// Goroutine 2: inject container lifecycle events concurrently
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case fake.eventsCh <- events.Message{Action: "start", Actor: events.Actor{ID: "ccccccccccc1"}}:
			}
		}
	}()

	// Let the chaos run briefly, then shut down
	time.Sleep(100 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		m.StopAll()
		close(done)
	}()

	select {
	case <-done:
		// In-flight scanner goroutines finished in bounded time
	case <-time.After(10 * time.Second):
		t.Fatal("StopAll did not finish in bounded time")
	}

	close(stop)
	wg.Wait()

	// Repeated shutdown must not panic
	m.StopAll()

	// No new scanners may start after shutdown, even if a reconcile or a
	// container start event slips in afterwards
	m.Reconcile()
	fake.eventsCh <- events.Message{Action: "start", Actor: events.Actor{ID: "ccccccccccc9"}}
	time.Sleep(50 * time.Millisecond)
	if got := scannerCount(m); got != 0 {
		t.Fatalf("no scanners should be active after shutdown, got %d", got)
	}

	// No new notifications are emitted once shutdown completed
	before := stub.count()
	time.Sleep(100 * time.Millisecond)
	if got := stub.count(); got != before {
		t.Fatalf("no notifications should be sent after shutdown, got %d new", got-before)
	}
}

// TestBaselineNotificationPushed covers the baseline behavior: with unchanged
// rules, a matching log line still produces a Telegram notification (via a
// local stub), and non-matching lines do not
func TestBaselineNotificationPushed(t *testing.T) {
	stub := setupTest(t)

	src := &mutableSource{}
	src.set(baseRuleData())
	reloadRules(t, src)

	fake := newFakeDocker()
	fake.addContainer("dddddddddddd", "app")
	fake.setLines("dddddddddddd",
		"2024-01-01 ERROR something broke",
		"2024-01-01 everything is fine",
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := NewLogScanManager(ctx, fake)
	if err := m.StartAll(); err != nil {
		t.Fatalf("StartAll failed: %v", err)
	}
	defer m.StopAll()

	// The matching line produces exactly one log-event notification
	waitFor(t, 3*time.Second, func() bool {
		return stub.countContaining("Error in container") == 1
	}, "expected one error notification for the matching log line")

	// The non-matching line produces nothing
	if got := stub.countContaining("everything is fine"); got != 0 {
		t.Fatalf("non-matching line should not notify, got %d messages", got)
	}
}
