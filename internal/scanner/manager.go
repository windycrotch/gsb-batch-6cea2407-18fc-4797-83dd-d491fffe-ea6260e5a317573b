package scanner

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/ilyxenc/rattle/internal/docker"
	"github.com/ilyxenc/rattle/internal/loganalyzer"
	"github.com/ilyxenc/rattle/internal/logger"
	"github.com/ilyxenc/rattle/internal/telegram"
)

// DockerClient abstracts the Docker API calls the manager needs, so tests can
// substitute a fake Docker daemon
type DockerClient interface {
	LogSource
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	Events(ctx context.Context, options events.ListOptions) (<-chan events.Message, <-chan error)
}

// LogScanManager manages log scanners for all running containers
type LogScanManager struct {
	Ctx      context.Context        // Shared context for cancellation
	Client   DockerClient           // Docker client
	Scanners map[string]*LogScanner // Map of active scanners by container ID
	Mu       sync.Mutex             // Mutex to protect Scanners map and the stopped flag
	wg       sync.WaitGroup         // Tracks active scanner goroutines
	stopped  bool                   // Set once StopAll begins: no new scanners may start
	stopOnce sync.Once              // Makes StopAll idempotent (repeated shutdown must not panic)
}

// NewLogScanManager creates a new LogScanManager instance
func NewLogScanManager(ctx context.Context, cli DockerClient) *LogScanManager {
	return &LogScanManager{
		Client:   cli,
		Ctx:      ctx,
		Scanners: make(map[string]*LogScanner),
	}
}

// StartAll starts log scanners for all currently running containers.
// Also starts a background goroutine to watch container lifecycle events
func (m *LogScanManager) StartAll() error {
	containers, err := m.Client.ContainerList(m.Ctx, container.ListOptions{
		All: false, // Only running containers
	})
	if err != nil {
		return err
	}

	// Save active containers for notification
	active := make([]docker.ContainerInfo, 0, len(containers))
	for _, c := range containers {
		ci := docker.NewContainerInfo(c)
		if shouldIgnoreContainer(ci) {
			continue
		}
		m.startScanner(c, true)
		active = append(active, ci)
	}

	telegram.Notify(telegram.Notification{
		Type:       telegram.NotificationContainersSummary,
		Containers: active,
	})

	go m.watchContainerEvents()

	return nil
}

// StopAll stops all active scanners and waits for them to finish.
// It is idempotent: calling it more than once is safe and does not panic.
// After StopAll begins, no new scanners are started
func (m *LogScanManager) StopAll() {
	m.stopOnce.Do(func() {
		m.Mu.Lock()
		m.stopped = true // Block any new scanner from starting (events, reconcile)
		for _, s := range m.Scanners {
			if s.Cancel != nil {
				s.Cancel()
			}
		}
		m.Mu.Unlock()

		m.wg.Wait() // Wait for all scanner goroutines to complete (bounded: contexts are cancelled)
	})
}

// Reconcile re-evaluates all running containers against the current rules
// snapshot. It is meant to be called after a rules reload so that containers
// which became excluded stop being scanned and containers which became
// included start being scanned. This also settles races between container
// start events and concurrent rule changes: the final state always matches
// the latest committed rules
func (m *LogScanManager) Reconcile() {
	m.Mu.Lock()
	if m.stopped {
		m.Mu.Unlock()
		return
	}
	m.Mu.Unlock()

	containers, err := m.Client.ContainerList(m.Ctx, container.ListOptions{
		All: false, // Only running containers
	})
	if err != nil {
		logger.Log.Warnf("Reconcile: failed to list containers: %v", err)
		return
	}

	for _, c := range containers {
		ci := docker.NewContainerInfo(c)

		if shouldIgnoreContainer(ci) {
			// Now excluded by the rules — stop scanning it (no stop notification:
			// the container itself is still running)
			m.stopScanner(ci.ID)
			continue
		}

		m.Mu.Lock()
		_, exists := m.Scanners[ci.ID]
		m.Mu.Unlock()

		if !exists {
			// Now included by the rules — start scanning it
			m.startScanner(c, true)
		}
	}
}

// stopScanner cancels and removes the scanner for the given container ID, if any
func (m *LogScanManager) stopScanner(id string) {
	m.Mu.Lock()
	if s, ok := m.Scanners[id]; ok {
		if s.Cancel != nil {
			s.Cancel()
		}
		delete(m.Scanners, id)
	}
	m.Mu.Unlock()
}

// startScanner creates and starts a log scanner for the given container.
// If a scanner already exists, it will be stopped and replaced.
// It is a no-op once shutdown has begun
func (m *LogScanManager) startScanner(c container.Summary, suppressNotify bool) {
	info := docker.NewContainerInfo(c)

	m.Mu.Lock()
	if m.stopped || m.Ctx.Err() != nil {
		m.Mu.Unlock()
		return // Shutting down — do not start new scans
	}

	// Cancel and remove existing scanner if present
	if old, exists := m.Scanners[info.ID]; exists {
		if old.Cancel != nil {
			old.Cancel()
		}
		delete(m.Scanners, info.ID)
	}

	// Create new context for this scanner
	ctx, cancel := context.WithCancel(m.Ctx)

	s := &LogScanner{
		Client:         m.Client,
		Container:      info,
		OnLog:          loganalyzer.AnalyzeLogLine,
		Since:          time.Now(),
		ReconnectDelay: 5 * time.Second,
		MaxRetry:       0,
		Cancel:         cancel,
	}
	m.Scanners[info.ID] = s

	// Register the goroutine while still holding the lock, so StopAll cannot
	// observe an empty WaitGroup and return while a new scanner is starting
	m.wg.Add(1)
	m.Mu.Unlock()

	// Notify about container start if not already started
	if !suppressNotify {
		telegram.Notify(telegram.Notification{
			Type:      telegram.NotificationContainerStart,
			Container: info,
		})
	}
	logger.Log.Infof("Started scanner for container %s", info.Name)

	go func() {
		defer m.wg.Done() // Signal that this scanner goroutine has finished

		// Start log scanner
		err := s.Start(ctx)

		if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
			telegram.Notify(telegram.Notification{
				Type:      telegram.NotificationContainerStopWithError,
				Container: info,
			})
			logger.Log.Warnw("Scanner stopped", "container", info.Name, "error", err)
		}

		// Remove scanner from the registry — but only if the registry still
		// points to THIS scanner. If we were replaced (container restart, rule
		// reconcile), the newer scanner's entry must stay so StopAll can
		// cancel it; otherwise the replacement would leak and block shutdown
		m.Mu.Lock()
		if cur, ok := m.Scanners[info.ID]; ok && cur == s {
			delete(m.Scanners, info.ID)
		}
		m.Mu.Unlock()

		// Skip notification if container stopped due to app shutdown or rule change
		if errors.Is(ctx.Err(), context.Canceled) {
			return
		}

		// Notify only if not in shutdown mode
		telegram.Notify(telegram.Notification{
			Type:      telegram.NotificationContainerStop,
			Container: info,
		})
		logger.Log.Infof("Scanner removed for container %s", info.Name)
	}()
}

// watchContainerEvents listens for Docker container start/stop/restart events and updates scanners accordingly
func (m *LogScanManager) watchContainerEvents() {
	eventFilter := filters.NewArgs()
	eventFilter.Add("type", "container")
	eventFilter.Add("event", "start")
	eventFilter.Add("event", "die")
	eventFilter.Add("event", "destroy")

	eventsCh, errsCh := m.Client.Events(m.Ctx, events.ListOptions{Filters: eventFilter})

	for {
		select {
		case <-m.Ctx.Done():
			return
		case event, ok := <-eventsCh:
			if !ok {
				return // Event stream closed
			}
			id := event.Actor.ID
			name := event.Actor.Attributes["name"]

			switch event.Action {
			case "start":
				logger.Log.Infof("Container started: %s", name)

				// Find full container info and start scanner
				containers, err := m.Client.ContainerList(m.Ctx, container.ListOptions{
					All: false,
				})
				if err != nil {
					logger.Log.Errorf("Failed to list containers: %v", err)
					continue
				}

				for _, c := range containers {
					if c.ID == id {
						ci := docker.NewContainerInfo(c)
						if shouldIgnoreContainer(ci) {
							logger.Log.Infof("Ignored container %s due to filters", name)
							continue
						}

						m.startScanner(c, false)
						break
					}
				}
			case "die", "destroy":
				logger.Log.Infof("Container stopped/destroyed: %s", name)

				// Cancel and remove scanner
				m.stopScanner(id)
			}
		case err, ok := <-errsCh:
			if !ok {
				return
			}
			logger.Log.Errorf("Docker event error: %v", err)

			return
		}
	}
}
