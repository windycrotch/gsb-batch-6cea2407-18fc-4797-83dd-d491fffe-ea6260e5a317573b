package managers

import (
	"time"

	"github.com/ilyxenc/rattle/internal/logger"
)

func Init() {
	// Initial reload of data for managers
	if err := Chats.Reload(); err != nil {
		logger.Log.Fatalf("Failed to load chat IDs: %v", err)
	}

	// Register table watchers (no duplicate interval)
	AddWatcher("chats", []string{"updated_at", "deleted_at"}, func() {
		if err := Chats.Reload(); err != nil {
			logger.Log.Warnf("Failed to reload chat IDs: %v", err)
		}
	})

	// Start polling every 15 seconds
	StartWatchers(15 * time.Second)
}
