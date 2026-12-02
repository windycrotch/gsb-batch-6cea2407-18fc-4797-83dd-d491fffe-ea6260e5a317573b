package main

import (
	"github.com/chainbound/apollo/types"
	"github.com/urfave/cli/v2"
)

func BuildFlags(opts *types.ApolloOpts) []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:        "realtime",
			Aliases:     []string{"R"},
			Usage:       "Run apollo in realtime",
			Destination: &opts.Realtime,
		},
		&cli.BoolFlag{
			Name:        "hybrid",
			Aliases:     []string{"H"},
			Usage:       "Backfill historical block ranges shard by shard, then seamlessly switch to live subscriptions",
			Destination: &opts.Hybrid,
		},
		&cli.Int64Flag{
			Name:        "shard-blocks",
			Usage:       "Maximum block span of one historical backfill shard in hybrid mode",
			Destination: &opts.ShardBlocks,
			Value:       1000,
		},
		&cli.IntFlag{
			Name:        "shard-retries",
			Usage:       "Extra retries for a failed backfill shard in hybrid mode",
			Destination: &opts.ShardRetries,
			Value:       3,
		},
		&cli.IntFlag{
			Name:        "max-reconnects",
			Usage:       "Maximum live subscription reconnect/catch-up rounds before exiting non-zero",
			Destination: &opts.MaxReconnects,
			Value:       5,
		},
		&cli.IntFlag{
			Name:        "reconnect-backoff",
			Usage:       "Base backoff in seconds between subscription reconnect attempts (exponential)",
			Destination: &opts.ReconnectBackoffSeconds,
			Value:       1,
		},
		&cli.IntFlag{
			Name:        "shard-backoff",
			Usage:       "Base backoff in milliseconds between shard retries (exponential)",
			Destination: &opts.ShardBackoffMillis,
			Value:       500,
		},
		&cli.IntFlag{
			Name:        "poll-interval",
			Usage:       "Polling interval in seconds for HTTP RPCs that cannot subscribe to logs",
			Destination: &opts.PollIntervalSeconds,
			Value:       2,
		},
		&cli.StringFlag{
			Name:        "state-dir",
			Usage:       "Directory for per-query shard checkpoints (enables resume after restart); empty disables persistence",
			Destination: &opts.StateDir,
			Value:       ".apollo-state",
		},
		&cli.BoolFlag{
			Name:        "db",
			Usage:       "Save results in database",
			Destination: &opts.Db,
		},
		&cli.BoolFlag{
			Name:        "csv",
			Usage:       "Save results in csv file",
			Destination: &opts.Csv,
		},
		&cli.BoolFlag{
			Name:        "stdout",
			Usage:       "Print to stdout",
			Destination: &opts.Stdout,
		},
		&cli.IntFlag{
			Name:        "rate-limit",
			Usage:       "Rate limit `RPS` in max requests per second",
			Destination: &opts.RateLimit,
			Value:       100,
		},
		&cli.IntFlag{
			Name:        "log-level",
			Usage:       "Log level from -1 to 5",
			Destination: &opts.LogLevel,
			Value:       1,
		},
		&cli.IntFlag{
			Name:        "log-parts",
			Usage:       "Amount of parts to filter logs in",
			Destination: &opts.LogParts,
			Value:       50,
		},
	}
}
