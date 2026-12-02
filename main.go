package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path"
	"sync"
	"syscall"
	"time"

	_ "embed"

	"github.com/chainbound/apollo/chainservice"
	"github.com/chainbound/apollo/db"
	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/hybrid"
	"github.com/chainbound/apollo/log"
	"github.com/chainbound/apollo/output"
	"github.com/chainbound/apollo/types"
	"github.com/rs/zerolog"

	"github.com/urfave/cli/v2"
)

//go:embed config.example.yml
var cfg []byte

//go:embed schema.example.hcl
var schema []byte

var logger zerolog.Logger

func main() {
	var opts types.ApolloOpts
	logger = log.NewLogger("main")

	app := &cli.App{
		Name:  "apollo",
		Usage: "Run the chain analyzer",
		Flags: BuildFlags(&opts),
		Commands: []*cli.Command{
			{
				Name:  "init",
				Usage: "Initialize apollo by creating the configs",
				Action: func(c *cli.Context) error {
					if err := Init(); err != nil {
						return err
					}

					return nil
				},
			},
		},
		Action: func(c *cli.Context) error {
			err := Run(opts)
			return err
		},
	}

	err := app.Run(os.Args)

	if err != nil {
		logger.Fatal().Err(err).Msg("running app")
	}
}

func Init() error {
	p, err := os.UserConfigDir()
	if err != nil {
		return err
	}

	dirPath := path.Join(p, "apollo")
	_, err = os.Stat(dirPath)
	if os.IsNotExist(err) {
		err := os.MkdirAll(dirPath, 0744)
		if err != nil {
			return err
		}
	}

	configPath := path.Join(dirPath, "config.yml")
	if err := os.WriteFile(configPath, cfg, 0644); err != nil {
		return err
	}
	fmt.Println("config written", configPath)

	schemaPath := path.Join(dirPath, "schema.hcl")
	if err := os.WriteFile(schemaPath, schema, 0644); err != nil {
		return err
	}
	fmt.Println("schema written", schemaPath)

	return nil
}

func Run(opts types.ApolloOpts) error {
	lvl := zerolog.Level(int8(opts.LogLevel))
	logger.Info().Int("log_level", int(lvl)).Msg("logger")
	zerolog.SetGlobalLevel(lvl)

	var pdb *db.DB

	confDir, err := ConfigDir()
	if err != nil {
		return err
	}

	confPath, err := ConfigPath()
	if err != nil {
		return err
	}

	config, err := NewConfig(confPath)
	if err != nil {
		return err
	}

	schema, err := dsl.NewSchema(confDir)
	if err != nil {
		return err
	}

	// Validate the schema
	if err := schema.Validate(opts); err != nil {
		return err
	}

	config.DbSettings.DefaultTimeout = time.Second * 20

	if opts.Db {
		pdb, err = db.NewDB(config.DbSettings).Connect()
		if err != nil {
			return err
		}

		// Create the cross-query idempotency table up front so keyed writes
		// do not race on DDL and any permission/connectivity problem is
		// visible immediately (keyed inserts retry the ensure lazily).
		if err := pdb.EnsureDedupTable(context.Background()); err != nil {
			logger.Warn().Err(err).Msg("could not ensure apollo_write_dedup table")
		}
	}

	defaultTimeout := time.Second * 30

	service := chainservice.NewChainService(defaultTimeout, opts.RateLimit, opts.LogParts, config.Rpc)
	if opts.PollIntervalSeconds > 0 {
		service.SetPollInterval(time.Duration(opts.PollIntervalSeconds) * time.Second)
	}

	out := output.NewOutputHandler()

	if opts.Db {
		out = out.WithDB(pdb)
	}

	if opts.Csv {
		out = out.WithCsv(output.NewCsvHandler())
	}

	if opts.Stdout {
		out = out.WithStdOut()
	}

	// Flush/close CSV files and the database pool when Run returns. Every CSV
	// row is flushed immediately anyway, but closing cleanly releases handles.
	defer func() {
		if closeErr := out.Close(); closeErr != nil {
			logger.Warn().Err(closeErr).Msg("error closing outputs")
		}
	}()

	if opts.Hybrid {
		return runHybrid(opts, schema, service, out)
	}

	setupCloseHandler(service)
	return runLegacy(opts, schema, service, out)
}

// runLegacy preserves the original historical / --realtime execution path.
func runLegacy(opts types.ApolloOpts, schema *dsl.DynamicSchema, service *chainservice.ChainService, out *output.OutputHandler) error {
	// First check if there are any methods to be called, it might just be events
	chainResults := make(chan types.CallResult)

	// Long timeout
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*30)
	defer cancel()

	startErr := make(chan error, 1)
	go func() {
		startErr <- service.Start(ctx, schema, opts, chainResults)
	}()

	for res := range chainResults {
		if res.Err != nil {
			logger.Warn().Str("chain", string(res.Chain)).Msg(res.Err.Error())
			continue
		}

		save, err := schema.EvalSave(service, res)
		if err != nil {
			return fmt.Errorf("evaluating save block: %w", err)
		}

		// Result got filtered out
		if save == nil {
			continue
		}

		err = out.HandleResult(res.QueryName, save)
		if err != nil {
			return fmt.Errorf("handling result: %w", err)
		}
	}

	if err := <-startErr; err != nil {
		return err
	}

	service.DumpMetrics()

	return nil
}

// queryCommitter evaluates a specific query's save block and writes the result
// through the shared output handler. Its mutex serializes commits for one query
// (a query can have both event and top-level method jobs); the output handler
// itself is safe for concurrent use across queries.
type queryCommitter struct {
	mu     sync.Mutex
	schema *dsl.DynamicSchema
	svc    *chainservice.ChainService
	out    *output.OutputHandler
	q      *dsl.QuerySchema
}

func newQueryCommitter(schema *dsl.DynamicSchema, svc *chainservice.ChainService, out *output.OutputHandler, q *dsl.QuerySchema) *queryCommitter {
	return &queryCommitter{schema: schema, svc: svc, out: out, q: q}
}

func (c *queryCommitter) Commit(ctx context.Context, rec hybrid.Record) error {
	cr, ok := rec.Value.(*types.CallResult)
	if !ok || cr == nil {
		return fmt.Errorf("hybrid committer for query %s: unexpected record type %T", c.q.Name, rec.Value)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	save, err := c.schema.EvalSaveQuery(c.q, c.svc, *cr)
	if err != nil {
		return fmt.Errorf("evaluating save block for query %s: %w", c.q.Name, err)
	}

	// Result got filtered out.
	if save == nil {
		return nil
	}

	return c.out.HandleResultWithMeta(ctx, c.q.Name, save, output.WriteMeta{Key: rec.Key})
}

// methodDedupKey gives method results a stable identity per query, contract and
// block (the hybrid method job emits one aggregated row per contract/block).
func methodDedupKey(cr types.CallResult) string {
	return fmt.Sprintf("method:%s:%s:%d", cr.QueryName, cr.ContractAddress.Hex(), cr.BlockNumber)
}

// runHybrid wires the hybrid backfill→live state machine for every query.
// Queries share the ChainService clients and rate limiter; each query runs as
// an independent supervised job with its own channel/lifecycle.
func runHybrid(opts types.ApolloOpts, schema *dsl.DynamicSchema, service *chainservice.ChainService, out *output.OutputHandler) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// A second interrupt forces an immediate exit instead of waiting forever
	// for a stuck request.
	go forceExitOnSecondSignal()

	// Connect every chain referenced by the schema once; all queries on the
	// same chain share the resulting CachedClient and rate limiter.
	connected := make(map[types.Chain]bool)
	for _, q := range schema.QuerySchemas {
		if connected[q.Chain] {
			continue
		}
		if _, err := service.Connect(ctx, q.Chain); err != nil {
			return fmt.Errorf("connecting chain %s for hybrid run: %w", q.Chain, err)
		}
		connected[q.Chain] = true
	}

	// Resolve start/end/interval blocks per query (timestamps etc.).
	for _, q := range schema.QuerySchemas {
		if err := service.PrepareQueryBlocks(ctx, schema, q); err != nil {
			return fmt.Errorf("resolving blocks for query %s: %w", q.Name, err)
		}
	}

	// Register the schema-declared save column order so CSV headers and SQL
	// columns stay stable across retries, reconnects and restarts.
	orders := make(map[string][]string, len(schema.QuerySchemas))
	for _, q := range schema.QuerySchemas {
		orders[q.Name] = q.SaveColumns()
	}
	out.RegisterColumns(orders)

	var checkpoints hybrid.CheckpointStore
	if opts.StateDir != "" {
		store, err := hybrid.NewFileCheckpointStore(opts.StateDir)
		if err != nil {
			return fmt.Errorf("initializing checkpoint store: %w", err)
		}
		checkpoints = store
	}

	hopts := hybrid.Options{
		ShardBlocks:       uint64(maxInt64(opts.ShardBlocks, 1)),
		MaxShardRetries:   opts.ShardRetries,
		ShardRetryBackoff: time.Duration(maxInt(opts.ShardBackoffMillis, 0)) * time.Millisecond,
		MaxReconnects:     opts.MaxReconnects,
		ReconnectBackoff:  time.Duration(maxInt(opts.ReconnectBackoffSeconds, 0)) * time.Second,
		DedupSize:         1 << 16,
	}

	jobs := make([]hybrid.Job, 0, len(schema.QuerySchemas)*2)
	runnable := 0

	for _, q := range schema.QuerySchemas {
		committer := newQueryCommitter(schema, service, out, q)
		hasEvents := q.HasContractEvents() || q.HasGlobalEvents()
		hasMethods := q.HasContractMethods()

		if hasEvents {
			src, err := chainservice.NewHybridSource(service, q)
			if err != nil {
				return fmt.Errorf("building hybrid source for query %s: %w", q.Name, err)
			}

			start := uint64(0)
			if q.StartBlock > 0 {
				start = uint64(q.StartBlock)
			}
			end := uint64(0)
			if q.EndBlock > 0 {
				end = uint64(q.EndBlock)
			}

			runner := hybrid.NewQueryRunner(q.Name, start, end, src, committer, hopts, checkpoints)
			jobs = append(jobs, runner.Run)
			runnable++
		}

		if hasMethods {
			query := q
			jobs = append(jobs, func(jobCtx context.Context) error {
				return service.RunHybridMethods(jobCtx, query, func(cr types.CallResult) error {
					return committer.Commit(jobCtx, hybrid.Record{
						Key:   methodDedupKey(cr),
						Block: cr.BlockNumber,
						Value: &cr,
					})
				})
			})
			runnable++
		}

		if !hasEvents && !hasMethods {
			logger.Warn().Str("query", q.Name).Msg("query defines neither events nor methods; skipping")
		}
	}

	if runnable == 0 {
		return errors.New("schema contains no runnable event or method queries")
	}

	logger.Info().Int("jobs", runnable).Msg("starting hybrid run: historical backfill then live")

	runErr := hybrid.RunJobs(ctx, jobs)

	service.DumpMetrics()

	if runErr != nil {
		// Outputs are flushed per row and OutputHandler.Close runs via the
		// deferred close in Run; already-written results are retained.
		logger.Error().Err(runErr).Msg("hybrid run terminated with a fatal error; written results were retained")
		return runErr
	}

	logger.Info().Msg("hybrid run stopped gracefully after draining in-flight results")
	return nil
}

// forceExitOnSecondSignal terminates the process on a second interrupt so a
// wedged request cannot trap the operator forever.
func forceExitOnSecondSignal() {
	c := make(chan os.Signal, 2)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)

	<-c
	logger.Warn().Msg("interrupt received; stopping new requests and draining in-flight results (press Ctrl+C again to force)")

	<-c
	logger.Error().Msg("second interrupt received; forcing exit")
	os.Exit(130)
}

func setupCloseHandler(svc *chainservice.ChainService) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-c
		logger.Warn().Msg("ctrl+c pressed, exiting...")
		svc.DumpMetrics()
		os.Exit(0)
	}()
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
