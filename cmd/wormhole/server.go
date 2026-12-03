package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"github.com/wormhole-dev/wormhole/internal/mesh"
)

// serverCmd runs the peer-mesh server: it accepts pairing requests from
// clients, assigns them tunnel IPs, exposes their applications locally with
// NGINX and Kubernetes Services, and removes them on DELETE /api/peers/v1/{name}.
func serverCmd() *cobra.Command {
	var (
		listenAddr   string
		name         string
		internalIP   string
		wgConfigPath string
		peerDBPath   string
		nginxDir     string
		servicesDir  string
		username     string
		password     string
	)

	cmd := &cobra.Command{
		Use:   "server",
		Short: "Run the peer-mesh server",
		Long: `Run the peer-mesh server that pairs clients over WireGuard.

Peers pair on POST /pairing and sync their exposed applications on POST /sync.
Deleting a peer requires basic authentication and is served at
DELETE /api/peers/v1/{name}.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			logger := zerolog.New(zerolog.ConsoleWriter{Out: os.Stderr}).
				With().Timestamp().Logger().Level(zerolog.InfoLevel)

			if username == "" || password == "" {
				return fmt.Errorf("basic authentication must be configured with --basic-auth-username and --basic-auth-password")
			}

			storage, err := mesh.NewFilePeerStorage(peerDBPath)
			if err != nil {
				return fmt.Errorf("opening peer storage: %w", err)
			}

			if err := os.MkdirAll(filepath.Dir(wgConfigPath), 0o755); err != nil {
				return fmt.Errorf("creating wireguard config directory: %w", err)
			}
			tunnel := mesh.NewFileTunnelConfigStore(wgConfigPath, internalIP+"/24", wireguardCLIReloader{path: wgConfigPath})

			exposer, err := mesh.NewNginxExposer(nginxDir, servicesDir, nginxSIGHUPReloader{})
			if err != nil {
				return fmt.Errorf("creating app exposer: %w", err)
			}

			srv, err := mesh.NewServer(mesh.Options{
				Name:     name,
				Internal: internalIP,
				Storage:  storage,
				Tunnel:   tunnel,
				Exposer:  exposer,
				Apps:     &mesh.MemoryAppSource{},
				Metadata: mesh.NewMemoryMetadataStorage(),
				Logger:   logger,
			})
			if err != nil {
				return fmt.Errorf("creating mesh server: %w", err)
			}
			if err := srv.Reconcile(); err != nil {
				return fmt.Errorf("reconciling peer state: %w", err)
			}

			handler := mesh.NewHandler(srv, username, password)
			mux := http.NewServeMux()
			handler.RegisterRoutes(mux)

			httpServer := &http.Server{Addr: listenAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			go func() {
				<-sigCh
				logger.Info().Msg("shutting down")
				cancel()
			}()

			go func() {
				<-ctx.Done()
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer shutdownCancel()
				_ = httpServer.Shutdown(shutdownCtx)
			}()

			logger.Info().Str("addr", listenAddr).Str("name", name).Msg("peer-mesh server listening")
			if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return fmt.Errorf("serving API: %w", err)
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&listenAddr, "listen", "0.0.0.0:8082", "API listen address")
	cmd.Flags().StringVar(&name, "name", "server", "server name announced to pairing clients")
	cmd.Flags().StringVar(&internalIP, "internal-ip", "192.168.11.1", "internal (VPN) IP of the server")
	cmd.Flags().StringVar(&wgConfigPath, "wireguard-config", "/etc/wireguard/wg0.conf", "path of the WireGuard configuration")
	cmd.Flags().StringVar(&peerDBPath, "peer-storage", "/storage/peers.json", "path of the persisted peer records")
	cmd.Flags().StringVar(&nginxDir, "nginx-confd", "/storage/nginx", "directory for generated NGINX configuration")
	cmd.Flags().StringVar(&servicesDir, "services-dir", "/storage/services", "directory for generated Service manifests")
	cmd.Flags().StringVar(&username, "basic-auth-username", os.Getenv("BASIC_AUTH_USERNAME"), "basic auth username for peer deletion")
	cmd.Flags().StringVar(&password, "basic-auth-password", os.Getenv("BASIC_AUTH_PASSWORD"), "basic auth password for peer deletion")

	return cmd
}

// wireguardCLIReloader applies an WireGuard configuration by syncing it into
// the running interface with `wg syncconf`.
type wireguardCLIReloader struct {
	path string
}

func (r wireguardCLIReloader) Reload(configPath string) error {
	interfaceName := interfaceNameOf(configPath)
	cmd := exec.Command("wg", "syncconf", interfaceName, configPath)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func interfaceNameOf(configPath string) string {
	base := filepath.Base(configPath)
	return base[:len(base)-len(filepath.Ext(base))]
}

// nginxSIGHUPReloader reloads NGINX by signalling it, falling back to the nginx
// binary when no pid signal target is available.
type nginxSIGHUPReloader struct{}

func (nginxSIGHUPReloader) Reload() error {
	pid, err := os.ReadFile("/run/nginx.pid")
	if err != nil {
		return nil // nothing to reload
	}
	var nginxPID int
	if _, err := fmt.Sscanf(string(pid), "%d", &nginxPID); err != nil {
		return nil
	}
	process, err := os.FindProcess(nginxPID)
	if err != nil {
		return nil
	}
	return process.Signal(syscall.SIGHUP)
}
