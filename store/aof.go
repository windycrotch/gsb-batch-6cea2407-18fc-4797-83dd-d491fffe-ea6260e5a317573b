// Package store implements a sharded concurrent in-memory key-value store with
// support for multiple data types, TTL-based expiration, and persistence.
//
// AOF format:
// The Append-Only File is a sequence of RESP arrays, one per mutating command.
// Each array contains the command name and its arguments as bulk strings.
// Expiring keys are logged with an absolute deadline ("SET key value PXAT
// <unix-millis>") so TTLs survive restarts and downtime. On startup the AOF is
// replayed by recovery.go, which is tolerant of truncated/corrupt tails.
package store

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// FsyncPolicy controls the durability/performance trade-off for AOF writes.
type FsyncPolicy int

const (
	// FsyncAlways fsyncs after every write. Highest durability, lowest throughput.
	FsyncAlways FsyncPolicy = iota
	// FsyncEverySec fsyncs once per second via a background goroutine.
	FsyncEverySec
	// FsyncNo lets the operating system handle flushing. Highest throughput.
	FsyncNo
)

func (p FsyncPolicy) String() string {
	switch p {
	case FsyncAlways:
		return "always"
	case FsyncEverySec:
		return "everysec"
	case FsyncNo:
		return "no"
	default:
		return "unknown"
	}
}

// AOFWriter handles append-only file operations. It is safe for concurrent use.
type AOFWriter struct {
	file        *os.File
	writer      *bufio.Writer
	done        chan struct{}
	filename    string
	mu          sync.Mutex
	closeOnce   sync.Once
	closeErr    error
	fsyncPolicy FsyncPolicy
}

// NewAOFWriter creates a new AOF writer for the given file with the specified
// fsync policy. If policy is FsyncEverySec, a background goroutine is started
// to flush the file once per second.
func NewAOFWriter(filename string, policy FsyncPolicy) (*AOFWriter, error) {
	file, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return nil, fmt.Errorf("failed to open AOF file: %w", err)
	}

	w := &AOFWriter{
		file:        file,
		writer:      bufio.NewWriter(file),
		filename:    filename,
		fsyncPolicy: policy,
		done:        make(chan struct{}),
	}

	if policy == FsyncEverySec {
		go w.backgroundFsync()
	}

	return w, nil
}

func (w *AOFWriter) backgroundFsync() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			w.mu.Lock()
			if err := w.writer.Flush(); err != nil {
				slog.Warn("aof background fsync: failed to flush", "error", err)
			}
			if err := w.file.Sync(); err != nil {
				slog.Warn("aof background fsync: failed to sync", "error", err)
			}
			w.mu.Unlock()
		}
	}
}

// LogOperation appends a RESP-encoded command to the AOF. The behavior depends
// on the configured fsync policy: FsyncAlways performs an immediate fsync,
// FsyncEverySec relies on the background goroutine, and FsyncNo leaves flushing
// to the OS. LogOperation flushes the buffered write to the OS on every call
// so that a file-size boundary recorded by a rewrite is accurate.
// LogOperation is safe for concurrent use.
func (w *AOFWriter) LogOperation(cmd []string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	data := resp.FormatCommand(cmd)
	if _, err := w.writer.Write(data); err != nil {
		return fmt.Errorf("failed to write operation: %w", err)
	}

	if err := w.writer.Flush(); err != nil {
		return fmt.Errorf("failed to flush operation: %w", err)
	}

	if w.fsyncPolicy == FsyncAlways {
		return w.file.Sync()
	}

	return nil
}

// Close flushes any buffered data, stops the background fsync goroutine,
// and closes the underlying file. It is idempotent and safe to call more
// than once.
func (w *AOFWriter) Close() error {
	w.closeOnce.Do(func() {
		if w.done != nil {
			close(w.done)
		}

		w.mu.Lock()
		defer w.mu.Unlock()

		if w.writer != nil {
			if err := w.writer.Flush(); err != nil {
				w.closeErr = err
			}
		}
		if w.file != nil {
			if err := w.file.Close(); err != nil && w.closeErr == nil {
				w.closeErr = err
			}
		}
	})
	return w.closeErr
}

// Filename returns the path to the AOF file.
func (w *AOFWriter) Filename() string {
	return w.filename
}

// FsyncPolicy returns the current durability policy of the writer.
func (w *AOFWriter) FsyncPolicy() FsyncPolicy {
	return w.fsyncPolicy
}

// EnableAOF creates a new AOFWriter and attaches it to the store.
// Subsequent mutating operations will be logged to the AOF. Any previously
// attached writer is closed first.
func (s *Store) EnableAOF(filename string, policy FsyncPolicy) error {
	writer, err := NewAOFWriter(filename, policy)
	if err != nil {
		return err
	}

	s.aofSwapMu.Lock()
	old := s.aof
	s.aof = writer
	s.aofSwapMu.Unlock()

	if old != nil {
		if err := old.Close(); err != nil {
			slog.Warn("failed to close previous AOF writer", "error", err)
		}
	}

	slog.Info("aof persistence enabled", "path", filename, "fsync_policy", policy.String(), "component", "aof")
	return nil
}

// DisableAOF closes the current AOF writer and detaches it from the store.
func (s *Store) DisableAOF() error {
	s.aofSwapMu.Lock()
	w := s.aof
	s.aof = nil
	s.aofSwapMu.Unlock()

	if w != nil {
		if err := w.Close(); err != nil {
			return err
		}
	}
	return nil
}
