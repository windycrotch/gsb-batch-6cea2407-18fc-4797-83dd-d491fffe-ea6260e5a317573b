package rules

import (
	"context"
	"time"

	"github.com/ilyxenc/rattle/internal/logger"
	"github.com/jackc/pgx/v5"
)

// NotifyChannel is the Postgres NOTIFY channel used to propagate rule changes
// from the API server to the scanner instantly
const NotifyChannel = "rattle_rules_changed"

// ListenChanges connects to Postgres and emits a signal on the returned
// channel every time a rule-change notification arrives. It reconnects with
// backoff on connection errors and stops when the context is cancelled
func ListenChanges(ctx context.Context, connString string) <-chan struct{} {
	ch := make(chan struct{}, 1)

	go func() {
		defer close(ch)

		for ctx.Err() == nil {
			conn, err := pgx.Connect(ctx, connString)
			if err != nil {
				logger.Log.Warnf("Rules listener: connect failed: %v", err)
				if !sleepCtx(ctx, 5*time.Second) {
					return
				}
				continue
			}

			if _, err := conn.Exec(ctx, "LISTEN "+NotifyChannel); err != nil {
				logger.Log.Warnf("Rules listener: LISTEN failed: %v", err)
				_ = conn.Close(context.Background())
				if !sleepCtx(ctx, 5*time.Second) {
					return
				}
				continue
			}

			logger.Log.Info("Rules listener: subscribed to Postgres notifications")

			for {
				if _, err := conn.WaitForNotification(ctx); err != nil {
					if ctx.Err() == nil {
						logger.Log.Warnf("Rules listener: connection lost: %v — reconnecting", err)
					}
					break
				}

				// Coalesce bursts: one pending signal is enough to trigger a reload
				select {
				case ch <- struct{}{}:
				default:
				}
			}

			_ = conn.Close(context.Background())
		}
	}()

	return ch
}

// sleepCtx sleeps for d, returning false if the context was cancelled first
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
