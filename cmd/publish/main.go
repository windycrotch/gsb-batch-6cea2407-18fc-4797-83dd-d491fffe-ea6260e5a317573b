// SPDX-License-Identifier: GPL-3.0-or-later

// Package main implements the scribe-publish command, which atomically
// publishes a directory of SQLite language packs as one consistent snapshot.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/scribe-org/scribe-server/internal/catalog"
	"github.com/scribe-org/scribe-server/internal/publish"
)

// run parses the given arguments and performs one publication. It is separated
// from main so it can be exercised in tests without invoking os.Exit.
func run(args []string) error {
	flags := flag.NewFlagSet("scribe-publish", flag.ContinueOnError)

	id := flags.String("id", "", "Required unique publication ID (for example a data version)")
	sourceDir := flags.String("source", "./packs/sqlite", "Directory containing the freshly built <LL>LanguageData.sqlite packs")
	catalogDir := flags.String("catalog", "./catalog", "Directory that stores published snapshots")
	workDir := flags.String("work", "./catalog-work", "Directory used for staging during publication")

	if err := flags.Parse(args); err != nil {
		return err
	}

	if *id == "" {
		return fmt.Errorf("the -id flag is required")
	}

	store := catalog.NewStore(*catalogDir)
	if err := store.Load(); err != nil {
		return fmt.Errorf("loading existing catalog: %w", err)
	}

	orchestrator := publish.NewOrchestrator(store, *workDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	result, err := orchestrator.Publish(ctx, publish.Release{
		ID:        *id,
		SourceDir: *sourceDir,
	})
	if err != nil {
		return err
	}

	if result.Reused {
		log.Printf("ℹ️ Snapshot %q is already active; nothing to publish", result.SnapshotID)
		return nil
	}

	log.Printf("✅ Published snapshot %q with languages %v and packs %v",
		result.SnapshotID, result.Codes, result.PackFiles)
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("Publication failed: %v", err)
	}
}
