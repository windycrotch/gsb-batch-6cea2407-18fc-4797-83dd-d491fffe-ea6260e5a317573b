package rules

import (
	"context"
	"time"

	"github.com/ilyxenc/rattle/internal/logger"
)

// Reloader periodically (and on push notifications) reloads the rule store and
// notifies a callback whenever a new snapshot was committed
type Reloader struct {
	Store    *Store          // Store to reload (use DefaultStore() for the process-wide one)
	Source   SourceFunc      // Where the raw rule data comes from
	Interval time.Duration   // Fallback polling interval (safety net next to push notifications)
	Notify   <-chan struct{} // Optional push channel (e.g. Postgres LISTEN/NOTIFY); nil disables it
	OnChange func(*Snapshot) // Called after a new snapshot was committed (e.g. to reconcile scanners)
}

// InitialLoad blocks until the first snapshot is successfully committed or the
// context is cancelled. The scanner must not start with an empty rule set
func (r *Reloader) InitialLoad(ctx context.Context) error {
	for {
		if err := r.Store.Reload(r.Source); err == nil {
			logger.Log.Infof("Rules loaded (snapshot v%d)", r.Store.Current().Version)
			return nil
		} else {
			logger.Log.Errorf("Failed to load rules: %v — retrying", err)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Run reloads the store whenever the polling ticker fires or a push
// notification arrives, until the context is cancelled. Reload failures are
// logged and the previous snapshot is kept
func (r *Reloader) Run(ctx context.Context) {
	interval := r.Interval
	if interval <= 0 {
		interval = 15 * time.Second
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.reloadOnce()
		case <-r.Notify: // A nil channel blocks forever — safe when push is disabled
			r.reloadOnce()
		}
	}
}

// reloadOnce performs a single reload and fires OnChange if a new snapshot was committed
func (r *Reloader) reloadOnce() {
	before := r.Store.Current()

	if err := r.Store.Reload(r.Source); err != nil {
		// Keep serving the last known-good snapshot
		logger.Log.Warnf("Rules reload failed, keeping previous snapshot: %v", err)
		return
	}

	after := r.Store.Current()
	if after == nil || after == before {
		return // Nothing changed
	}

	logger.Log.Infof("Rules reloaded (snapshot v%d)", after.Version)

	if r.OnChange != nil {
		r.OnChange(after)
	}
}
