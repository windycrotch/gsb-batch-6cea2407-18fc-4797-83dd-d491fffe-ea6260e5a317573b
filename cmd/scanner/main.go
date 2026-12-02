package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ilyxenc/rattle/internal/config"
	"github.com/ilyxenc/rattle/internal/database"
	"github.com/ilyxenc/rattle/internal/docker"
	"github.com/ilyxenc/rattle/internal/logger"
	"github.com/ilyxenc/rattle/internal/managers"
	"github.com/ilyxenc/rattle/internal/rules"
	"github.com/ilyxenc/rattle/internal/scanner"
	"github.com/ilyxenc/rattle/internal/telegram"
)

func main() {
	// Load environment configuration from .env or system
	config.Load()
	// Initialize the global logger
	logger.Init("./logs/rattle.log")
	defer logger.Log.Sync() // Flush logs on shutdown

	// Connect to database
	if err := database.Connect(); err != nil {
		logger.Log.Fatal("Failed to connect to database:", err)
	}
	// Run migrations
	if err := database.AutoMigrate(); err != nil {
		logger.Log.Fatal("Failed to migrate database:", err)
	}
	// Initialize data (chat IDs, patterns, exclusions)
	if err := database.Initialize(); err != nil {
		logger.Log.Fatal("Failed to initialize database data:", err)
	}

	// Register observers AFTER DB init but BEFORE logic starts and reload managers
	managers.Init()
	defer managers.StopWatchers() // Idempotent — safe on any exit path

	// Initialize Telegram client
	telegram.Init()

	// Create context that cancels on interrupt or SIGTERM
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Load the initial rules snapshot before scanning anything, so decisions
	// are never made with an empty rule set
	reloader := &rules.Reloader{
		Store:    rules.DefaultStore(),
		Source:   rules.GormSource,
		Interval: 15 * time.Second, // Fallback poll; Postgres NOTIFY below gives instant propagation
		Notify: rules.ListenChanges(ctx, fmt.Sprintf(
			"postgres://%s:%s@%s:%d/%s",
			config.Cfg.Postgres.User, config.Cfg.Postgres.Password,
			config.Cfg.Postgres.Host, config.Cfg.Postgres.Port, config.Cfg.Postgres.Database,
		)),
	}
	if err := reloader.InitialLoad(ctx); err != nil {
		logger.Log.Fatal("Failed to load initial rules:", err)
	}

	// Log and notify that Rattle has started
	logger.Log.Infof("🚀 Rattle started in %s mode", config.Cfg.Env)
	telegram.Notify(telegram.Notification{
		Type: telegram.NotificationStartedRattle,
	})

	// Create Docker client and log scan manager
	cli := docker.NewClient()
	manager := scanner.NewLogScanManager(ctx, cli)

	// Whenever a new rules snapshot is committed, re-evaluate all running
	// containers so scanning decisions match the latest committed rules
	reloader.OnChange = func(snap *rules.Snapshot) {
		manager.Reconcile()
	}
	go reloader.Run(ctx)

	// Start scanning container logs in the background
	go manager.StartAll()

	// Wait until shutdown signal is received
	<-ctx.Done()

	// Notify about the shutdown first, then close the gate so no new alerts
	// (log events, container stops) are sent while scanners wind down
	logger.Log.Info("🛑 Shutting down Rattle")
	telegram.Notify(telegram.Notification{
		Type: telegram.NotificationShutDownRattle,
	})
	telegram.BeginShutdown()

	// Stop all scanners and wait for in-flight goroutines to finish (bounded:
	// their contexts are cancelled)
	manager.StopAll()
}
