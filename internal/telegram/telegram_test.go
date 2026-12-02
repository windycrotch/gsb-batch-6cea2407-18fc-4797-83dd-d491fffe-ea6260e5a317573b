package telegram

import (
	"sync"
	"testing"

	"github.com/ilyxenc/rattle/internal/config"
	"github.com/ilyxenc/rattle/internal/docker"
	"github.com/ilyxenc/rattle/internal/logger"
	"go.uber.org/zap"
)

// TestNotifySuppressedAfterShutdown verifies that no new notifications are
// sent once shutdown has begun, and that BeginShutdown is idempotent
func TestNotifySuppressedAfterShutdown(t *testing.T) {
	logger.Log = zap.NewNop().Sugar()
	config.Cfg = &config.Config{}

	var mu sync.Mutex
	var sent []string

	oldSender := Sender
	Sender = func(msg string) {
		mu.Lock()
		defer mu.Unlock()
		sent = append(sent, msg)
	}
	defer func() {
		Sender = oldSender
		shuttingDown.Store(false) // Reset the gate for other tests
	}()

	shuttingDown.Store(false)

	Notify(Notification{
		Type:      NotificationContainerStart,
		Container: docker.ContainerInfo{Name: "app"},
	})

	mu.Lock()
	if len(sent) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 notification before shutdown, got %d", len(sent))
	}
	mu.Unlock()

	BeginShutdown()
	BeginShutdown() // Repeated shutdown must not panic

	Notify(Notification{
		Type:      NotificationLogEvent,
		EventType: "error",
		Details:   "ERROR after shutdown",
		Container: docker.ContainerInfo{Name: "app"},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(sent) != 1 {
		t.Fatalf("no notifications should be sent after shutdown, got %d", len(sent))
	}
}
