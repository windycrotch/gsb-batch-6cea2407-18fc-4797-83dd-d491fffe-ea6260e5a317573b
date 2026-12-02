package cmd

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hoangNguyenDev3/kache/pubsub"
	"github.com/hoangNguyenDev3/kache/server"
	"github.com/hoangNguyenDev3/kache/store"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

func init() {
	// Set a default logger early so packages can log before runServer configures the level
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	serverCmd := &cobra.Command{
		Use:   "server",
		Short: "Start the Redis clone server",
		Long: `Start the Redis clone server with both RESP and HTTP APIs.
Example: redis-clone server --resp-port 6379 --http-port 8080`,
		RunE: runServer,
	}

	// Server flags
	serverCmd.Flags().Int("resp-port", 6379, "RESP protocol port")
	serverCmd.Flags().Int("http-port", 8080, "HTTP API port")
	serverCmd.Flags().String("auth-token", "", "Authentication token for HTTP API")

	// Persistence flags
	serverCmd.Flags().Bool("rdb-enabled", true, "Enable RDB persistence")
	serverCmd.Flags().String("rdb-path", "dump.rdb", "Path to RDB file")
	serverCmd.Flags().Bool("aof-enabled", true, "Enable AOF persistence")
	serverCmd.Flags().String("aof-path", "appendonly.aof", "Path to AOF file")
	serverCmd.Flags().String("aof-fsync", "everysec", "AOF fsync policy (always, everysec, no)")

	// Bind flags to viper
	_ = viper.BindPFlags(serverCmd.Flags()) // viper bind errors are programming errors

	rootCmd.AddCommand(serverCmd)
}

// runServer initializes the Kache store, loads persistence files, starts the
// TCP and HTTP servers, and blocks until an interrupt signal is received.
func runServer(cmd *cobra.Command, args []string) error {
	// Configure slog based on log-level flag
	logLevel := strings.ToLower(viper.GetString("log.level"))
	var level slog.Level
	switch logLevel {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	slog.Info("starting server", "resp_port", viper.GetInt("resp-port"), "http_port", viper.GetInt("http-port"))

	// Load TLS configuration if enabled
	var tlsConfig *tls.Config
	var certFile, keyFile string
	if viper.GetBool("tls.enabled") {
		certFile = viper.GetString("tls.cert")
		keyFile = viper.GetString("tls.key")
		if certFile == "" || keyFile == "" {
			return errors.New("TLS is enabled but both --tls-cert and --tls-key must be provided")
		}
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return fmt.Errorf("failed to load TLS key pair: %w", err)
		}
		tlsConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
		}
		slog.Info("TLS enabled", "cert", certFile, "key", keyFile)
	}

	// Initialize store
	storeConfig := &store.StoreConfig{
		AOFPath: viper.GetString("aof-path"),
		RDBPath: viper.GetString("rdb-path"),
	}

	// Create store
	s := store.New(storeConfig)

	// Parse AOF fsync policy
	fsyncStr := viper.GetString("aof-fsync")
	var fsyncPolicy store.FsyncPolicy
	switch fsyncStr {
	case "always":
		fsyncPolicy = store.FsyncAlways
	case "everysec":
		fsyncPolicy = store.FsyncEverySec
	case "no":
		fsyncPolicy = store.FsyncNo
	default:
		fsyncPolicy = store.FsyncEverySec
	}

	// Recover persistence state: RDB snapshot first, then tolerant AOF
	// replay, then attach the new AOF writer. The recovery barrier makes
	// any writes arriving during this window wait until replay completes.
	rdbPath := viper.GetString("rdb-path")
	aofPath := viper.GetString("aof-path")
	recoveryReport, err := s.RecoverPersistence(
		rdbPath,
		aofPath,
		viper.GetBool("rdb-enabled"),
		viper.GetBool("aof-enabled"),
		fsyncPolicy,
	)
	if err != nil {
		slog.Warn("persistence recovery reported an error", "error", err)
	}
	if recoveryReport != nil && recoveryReport.AOF != nil && recoveryReport.AOF.Corrupt {
		slog.Warn("AOF tail corruption was skipped during recovery; damaged positions reported",
			"path", aofPath,
			"skipped_entries", recoveryReport.AOF.SkippedEntries,
			"offsets", recoveryReport.AOF.SkippedOffsets)
	}

	// Start TCP server
	tcpConfig := &server.Config{
		ClientTimeout: 30 * time.Second,
		TLSConfig:     tlsConfig,
	}
	ps := pubsub.New()
	tcpServer := server.NewTCPServer(s, tcpConfig, ps)
	go func() {
		if err := tcpServer.Start(fmt.Sprintf(":%d", viper.GetInt("resp-port"))); err != nil {
			slog.Error("failed to start TCP server", "error", err)
		}
	}()

	// Start HTTP server
	server.Version = Version
	httpServer := server.NewHTTPServer(s, viper.GetString("auth-token"))
	if tlsConfig != nil {
		httpServer.SetTLS(certFile, keyFile)
	}
	go func() {
		if err := httpServer.Start(fmt.Sprintf(":%d", viper.GetInt("http-port"))); err != nil {
			slog.Error("failed to start HTTP server", "error", err)
		}
	}()

	// Wait for shutdown signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	// Graceful shutdown
	slog.Info("shutting down")
	if err := tcpServer.Stop(); err != nil {
		slog.Warn("tcp server stop error", "error", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(ctx); err != nil {
		slog.Warn("http server shutdown error", "error", err)
	}

	// Save the RDB snapshot while the AOF writer is still attached. SaveRDB
	// records an RDB-base marker in the AOF so the next recovery can treat the
	// snapshot as the baseline and replay only the incremental tail.
	if viper.GetBool("rdb-enabled") {
		if err := s.SaveRDB(rdbPath); err != nil {
			slog.Warn("failed to save RDB", "error", err, "path", rdbPath)
		}
	}

	// Stop the store last: this signals background goroutines and closes the
	// AOF writer after the final snapshot/marker have been persisted.
	s.Stop()

	return nil
}
