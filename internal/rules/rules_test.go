package rules

import (
	"errors"
	"sync"
	"testing"

	"github.com/ilyxenc/rattle/internal/docker"
	"github.com/ilyxenc/rattle/internal/logger"
	"github.com/ilyxenc/rattle/internal/models"
	"go.uber.org/zap"
)

func init() {
	logger.Log = zap.NewNop().Sugar()
}

func containerInfo(name string) docker.ContainerInfo {
	return docker.ContainerInfo{
		ID:      "0123456789abcdef",
		Name:    name,
		Image:   name + ":latest",
		ShortID: "0123456789ab",
	}
}

func errorRuleData() Data {
	return Data{
		Mode: models.Blacklist,
		Logs: []models.LogExclusion{
			{Pattern: `(?i)\berror\b`, MatchType: models.MatchTypeInclude, EventType: models.EventTypeError},
		},
	}
}

// TestSnapshotContainerDecisions verifies blacklist and whitelist evaluation
func TestSnapshotContainerDecisions(t *testing.T) {
	snap, err := BuildSnapshot(Data{
		Mode: models.Blacklist,
		Containers: []models.Container{
			{Type: models.ContainerName, Value: "rattle", Mode: models.Blacklist},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot failed: %v", err)
	}

	if !snap.ShouldIgnoreContainer(containerInfo("rattle-scanner")) {
		t.Error("blacklisted name should be ignored")
	}
	if snap.ShouldIgnoreContainer(containerInfo("nginx")) {
		t.Error("non-matching container should be scanned in blacklist mode")
	}

	snap, err = BuildSnapshot(Data{
		Mode: models.Whitelist,
		Containers: []models.Container{
			{Type: models.ContainerName, Value: "nginx", Mode: models.Whitelist},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot failed: %v", err)
	}

	if snap.ShouldIgnoreContainer(containerInfo("nginx")) {
		t.Error("whitelisted name should be scanned")
	}
	if !snap.ShouldIgnoreContainer(containerInfo("redis")) {
		t.Error("non-matching container should be ignored in whitelist mode")
	}
}

// TestSnapshotDetectEventType verifies log line matching against include/exclude patterns
func TestSnapshotDetectEventType(t *testing.T) {
	snap, err := BuildSnapshot(Data{
		Mode: models.Blacklist,
		Logs: []models.LogExclusion{
			{Pattern: `(?i)\berror\b`, MatchType: models.MatchTypeInclude, EventType: models.EventTypeError},
			{Pattern: `(?i)healthcheck`, MatchType: models.MatchTypeExclude},
		},
	})
	if err != nil {
		t.Fatalf("BuildSnapshot failed: %v", err)
	}

	if got := snap.DetectEventType("2024-01-01 ERROR disk full"); got != models.EventTypeError {
		t.Errorf("expected error match, got %q", got)
	}
	if got := snap.DetectEventType("ERROR in healthcheck endpoint"); got != "" {
		t.Errorf("excluded line should not match, got %q", got)
	}
	if got := snap.DetectEventType("everything is fine"); got != "" {
		t.Errorf("plain line should not match, got %q", got)
	}
}

// TestReloadFailureKeepsLastGoodSnapshot: a failing source or invalid data
// must not drop the scanner into an empty rule state
func TestReloadFailureKeepsLastGoodSnapshot(t *testing.T) {
	store := NewStore()

	if err := store.Reload(func() (Data, error) { return errorRuleData(), nil }); err != nil {
		t.Fatalf("initial reload failed: %v", err)
	}
	good := store.Current()
	if good == nil {
		t.Fatal("expected a committed snapshot")
	}

	// Source failure
	srcErr := errors.New("database unreachable")
	err := store.Reload(func() (Data, error) { return Data{}, srcErr })
	if !errors.Is(err, srcErr) {
		t.Fatalf("expected source error, got %v", err)
	}
	if store.Current() != good {
		t.Error("snapshot must be kept after a failed reload")
	}

	// Invalid data (unknown filtering mode)
	err = store.Reload(func() (Data, error) { return Data{Mode: "bogus"}, nil })
	if err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if store.Current() != good {
		t.Error("snapshot must be kept after an invalid reload")
	}

	// Decisions still work according to the last good snapshot
	if got := good.DetectEventType("ERROR something"); got != models.EventTypeError {
		t.Errorf("last good snapshot should still match, got %q", got)
	}
}

// TestReloadNoOpWhenUnchanged: reloading identical content must not publish a new version
func TestReloadNoOpWhenUnchanged(t *testing.T) {
	store := NewStore()

	src := func() (Data, error) { return errorRuleData(), nil }

	if err := store.Reload(src); err != nil {
		t.Fatalf("initial reload failed: %v", err)
	}
	first := store.Current()

	if err := store.Reload(src); err != nil {
		t.Fatalf("second reload failed: %v", err)
	}
	if store.Current() != first {
		t.Error("identical reload should keep the same snapshot")
	}

	// Changed content publishes a new version
	changed := errorRuleData()
	changed.Containers = []models.Container{{Type: models.ContainerName, Value: "app", Mode: models.Blacklist}}
	if err := store.Reload(func() (Data, error) { return changed, nil }); err != nil {
		t.Fatalf("changed reload failed: %v", err)
	}
	if store.Current().Version != first.Version+1 {
		t.Errorf("expected version %d, got %d", first.Version+1, store.Current().Version)
	}
}

// TestSnapshotConsistencyUnderConcurrentReload: readers must always observe
// one complete snapshot — mode and rule lists from the same commit, never a mix
func TestSnapshotConsistencyUnderConcurrentReload(t *testing.T) {
	store := NewStore()

	app := containerInfo("app")
	web := containerInfo("web")

	// Dataset A: whitelist mode, only "app" allowed → app scanned, web ignored
	dataA := Data{
		Mode:       models.Whitelist,
		Containers: []models.Container{{Type: models.ContainerName, Value: "app", Mode: models.Whitelist}},
	}
	// Dataset B: blacklist mode, "app" excluded → app ignored, web scanned
	dataB := Data{
		Mode:       models.Blacklist,
		Containers: []models.Container{{Type: models.ContainerName, Value: "app", Mode: models.Blacklist}},
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Writer: alternate between the two committed rule sets
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			d := dataA
			if i%2 == 1 {
				d = dataB
			}
			if err := store.Reload(func() (Data, error) { return d, nil }); err != nil {
				t.Errorf("reload failed: %v", err)
				return
			}
		}
	}()

	// Readers: every observation must match either A or B completely.
	// A mixed snapshot would make both containers ignored (whitelist mode
	// without its entries) or both scanned (blacklist mode without its entries)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snap := store.Current()
				if snap == nil {
					continue
				}
				appIgnored := snap.ShouldIgnoreContainer(app)
				webIgnored := snap.ShouldIgnoreContainer(web)
				if appIgnored == webIgnored {
					t.Errorf("torn snapshot detected: app ignored=%v, web ignored=%v (mode=%s)", appIgnored, webIgnored, snap.Mode)
					return
				}
			}
		}()
	}

	// Let writer and readers run concurrently for a bit
	for i := 0; i < 1000; i++ {
		snap := store.Current()
		if snap != nil {
			_ = snap.ShouldIgnoreContainer(app)
		}
	}
	close(stop)
	wg.Wait()
}
