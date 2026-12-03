package mesh

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// NginxExposer publishes remote applications with NGINX stream configuration
// and a Kubernetes Service manifest. Each application gets one file in the
// NGINX conf directory and one file in the Service directory; both files are
// named after the peer and the app, so a peer's whole footprint can be found
// again and withdrawn.
//
// Snapshot copies the current files in memory, so a failed batch of changes can
// be put back exactly as it was.
type NginxExposer struct {
	mtx      sync.Mutex
	nginxDir string
	svcDir   string
	reloader Reloader
}

// Reloader asks NGINX to reload its configuration.
type Reloader interface {
	Reload() error
}

// NewNginxExposer creates an exposer that writes NGINX configuration into
// nginxDir and Service manifests into svcDir, calling reloader after changes.
func NewNginxExposer(nginxDir, svcDir string, reloader Reloader) (*NginxExposer, error) {
	if err := os.MkdirAll(nginxDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating nginx config directory: %w", err)
	}
	if err := os.MkdirAll(svcDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating service manifest directory: %w", err)
	}
	return &NginxExposer{nginxDir: nginxDir, svcDir: svcDir, reloader: reloader}, nil
}

// fileSnapshot is the in-memory copy of the published files.
type fileSnapshot struct {
	files map[string][]byte
}

// Snapshot implements AppExposer.
func (e *NginxExposer) Snapshot() Snapshot {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	files := map[string][]byte{}
	for _, dir := range []string{e.nginxDir, e.svcDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			data, readErr := os.ReadFile(filepath.Join(dir, entry.Name()))
			if readErr != nil {
				continue
			}
			files[filepath.Join(dir, entry.Name())] = data
		}
	}
	return &fileSnapshot{files: files}
}

// Restore implements AppExposer.
func (e *NginxExposer) Restore(snapshot Snapshot) error {
	fs, ok := snapshot.(*fileSnapshot)
	if !ok || fs == nil {
		return fmt.Errorf("incompatible exposer snapshot")
	}
	e.mtx.Lock()
	defer e.mtx.Unlock()

	// Remove files created after the snapshot, then rewrite the snapshot files.
	for _, dir := range []string{e.nginxDir, e.svcDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			p := filepath.Join(dir, entry.Name())
			if _, inSnapshot := fs.files[p]; !inSnapshot {
				_ = os.Remove(p)
			}
		}
	}
	for p, data := range fs.files {
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return fmt.Errorf("restoring exposed app file: %w", err)
		}
	}
	return e.reload()
}

// Expose implements AppExposer.
func (e *NginxExposer) Expose(app App) error {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	if err := e.writeNginx(app); err != nil {
		return err
	}
	if err := e.writeService(app); err != nil {
		_ = os.Remove(e.nginxPath(app))
		return err
	}
	return e.reload()
}

// Withdraw implements AppExposer.
func (e *NginxExposer) Withdraw(app App) error {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	var firstErr error
	for _, p := range []string{e.nginxPath(app), e.servicePath(app)} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			if firstErr == nil {
				firstErr = fmt.Errorf("removing exposed app file: %w", err)
			}
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return e.reload()
}

func (e *NginxExposer) nginxPath(app App) string {
	return filepath.Join(e.nginxDir, fmt.Sprintf("remote-%s-%s.conf", escapeName(app.Peer), escapeName(app.Name)))
}

func (e *NginxExposer) servicePath(app App) string {
	return filepath.Join(e.svcDir, fmt.Sprintf("remote-%s-%s.yaml", escapeName(app.Peer), escapeName(app.Name)))
}

// escapeName makes a peer or app name safe to use inside a file name and to
// split back out of it: the separator and the escape character are percent
// encoded, so `remote-<peer>-<app>.conf` is unambiguous for any names.
func escapeName(value string) string {
	return strings.NewReplacer("%", "%25", "-", "%2D").Replace(value)
}

func unescapeName(value string) string {
	return strings.NewReplacer("%2D", "-", "%25", "%").Replace(value)
}

func (e *NginxExposer) writeNginx(app App) error {
	port := app.OriginalPort
	if port == 0 {
		port = 80
	}
	// The stream listener is the app's own port, and the proxy target is the
	// peer-side address that already includes the tunnel-assigned port.
	content := fmt.Sprintf(`# [%s] %s
server {
	listen 0.0.0.0:%d;
	proxy_pass %s;
}
`, app.Peer, app.Name, port, app.Address)
	if err := os.WriteFile(e.nginxPath(app), []byte(content), 0o644); err != nil {
		return fmt.Errorf("writing nginx config for %s/%s: %w", app.Peer, app.Name, err)
	}
	return nil
}

func (e *NginxExposer) writeService(app App) error {
	port := app.OriginalPort
	if port == 0 {
		port = 80
	}
	content := fmt.Sprintf(`apiVersion: v1
kind: Service
metadata:
  name: wormhole-%s-%s
  labels:
    wormhole.glothriel.github.com/peer: %s
spec:
  ports:
    - name: %s
      port: %d
      targetPort: %d
  selector:
    wormhole.glothriel.github.com/peer: %s
`, sanitizeLabel(app.Peer), sanitizeLabel(app.Name), app.Peer, sanitizeLabel(app.Name), port, port, app.Peer)
	if err := os.WriteFile(e.servicePath(app), []byte(content), 0o644); err != nil {
		return fmt.Errorf("writing service manifest for %s/%s: %w", app.Peer, app.Name, err)
	}
	return nil
}

func (e *NginxExposer) reload() error {
	if e.reloader == nil {
		return nil
	}
	if err := e.reloader.Reload(); err != nil {
		return fmt.Errorf("reloading nginx: %w", err)
	}
	return nil
}

func sanitizeLabel(value string) string {
	replacer := strings.NewReplacer(".", "-", "_", "-", "/", "-")
	cleaned := replacer.Replace(strings.ToLower(value))
	if cleaned == "" || len(cleaned) > 63 {
		cleaned = cleaned[:min(len(cleaned), 63)]
		if cleaned == "" {
			return "unknown"
		}
	}
	return cleaned
}

// PublishedApps lists the applications this exposer currently publishes, read
// back from the files it wrote. It is used on startup to reconcile the exposer
// with the stored peers.
func (e *NginxExposer) PublishedApps() []App {
	e.mtx.Lock()
	defer e.mtx.Unlock()
	entries, err := os.ReadDir(e.nginxDir)
	if err != nil {
		return nil
	}
	apps := make([]App, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "remote-") || !strings.HasSuffix(name, ".conf") {
			continue
		}
		trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "remote-"), ".conf")
		parts := strings.SplitN(trimmed, "-", 2)
		if len(parts) != 2 {
			continue
		}
		apps = append(apps, App{Peer: unescapeName(parts[0]), Name: unescapeName(parts[1])})
	}
	sort.Slice(apps, func(i, j int) bool {
		if apps[i].Peer != apps[j].Peer {
			return apps[i].Peer < apps[j].Peer
		}
		return apps[i].Name < apps[j].Name
	})
	return apps
}
