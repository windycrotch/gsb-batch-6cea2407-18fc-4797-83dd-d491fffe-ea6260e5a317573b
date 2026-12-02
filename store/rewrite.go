package store

// BGREWRITEAOF implementation.
//
// The rewrite produces a compacted AOF from the current dataset and replaces
// the active journal atomically. To avoid losing writes that arrive while the
// rewrite is in progress, the process is:
//
//  1. Serialize rewrites with rewriteMu.
//  2. Acquire the global shard barrier (LockAll) and take a consistent snapshot
//     of the dataset into an in-memory buffer. While the barrier is held no
//     mutation can be in its shard critical section, so the snapshot is a
//     point-in-time state. Record the size of the old AOF at this boundary;
//     every committed write up to this point has already been flushed to the
//     old file by LogOperation.
//  3. Release the barrier and write the snapshot to "<aof>.tmp". Each key is
//     emitted as a full-state reconstruction (a leading DEL plus SET/HSET/
//     RPUSH with absolute PXAT deadlines), so replaying the new file over a
//     pre-existing RDB baseline still converges.
//  4. Under aofSwapMu (which also serializes every append): close the old
//     writer, copy the old AOF bytes after the boundary offset (the delta of
//     writes that landed after the snapshot) into the temp file, sync it,
//     atomically rename it over the old path, and open a fresh writer that
//     becomes the active s.aof.
//
// Any failure before the rename leaves the original AOF file and the live
// writer untouched, so the old AOF stays loadable and the store keeps
// accepting writes.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// ErrRewriteInProgress is returned by RewriteAOF when another rewrite is
// already running.
var ErrRewriteInProgress = errors.New("AOF rewrite already in progress")

// rewriteStatus records the outcome of the most recent background rewrite.
type rewriteStatus struct {
	mu      sync.Mutex
	lastErr error
	lastAt  time.Time
}

func (r *rewriteStatus) set(err error) {
	r.mu.Lock()
	r.lastErr = err
	r.lastAt = time.Now()
	r.mu.Unlock()
}

// LastRewriteError returns the error (nil on success) of the most recent
// background AOF rewrite.
func (s *Store) LastRewriteError() error {
	s.rewriteStatus.mu.Lock()
	defer s.rewriteStatus.mu.Unlock()
	return s.rewriteStatus.lastErr
}

// RewriteAOF creates a new compacted AOF from the current dataset and swaps it
// into place. It is safe to call concurrently with normal writes. If another
// rewrite is already running it returns ErrRewriteInProgress. When AOF is not
// enabled it returns nil.
func (s *Store) RewriteAOF() error {
	if !s.rewriteMu.TryLock() {
		return ErrRewriteInProgress
	}
	defer s.rewriteMu.Unlock()
	return s.rewriteAOF()
}

// RewriteAOFBackground launches RewriteAOF in a background goroutine. The
// returned channel receives the rewrite error (nil when successful) and is
// closed after the rewrite finishes. If a rewrite is already in progress the
// channel receives ErrRewriteInProgress.
//
// The return value may be ignored by callers that only want to kick off the
// rewrite (e.g. the BGREWRITEAOF RESP command).
func (s *Store) RewriteAOFBackground() <-chan error {
	done := make(chan error, 1)
	go func() {
		if !s.rewriteMu.TryLock() {
			done <- ErrRewriteInProgress
			close(done)
			return
		}
		defer s.rewriteMu.Unlock()

		err := s.rewriteAOF()
		s.rewriteStatus.set(err)
		if err != nil {
			slog.Error("background aof rewrite failed", "error", err, "component", "aof")
		} else {
			slog.Info("background aof rewrite completed", "component", "aof")
		}
		done <- err
		close(done)
	}()
	return done
}

func (s *Store) rewriteAOF() error {
	s.aofSwapMu.Lock()
	w := s.aof
	filename := ""
	policy := FsyncNo
	if w != nil {
		filename = w.Filename()
		policy = w.FsyncPolicy()
	}
	s.aofSwapMu.Unlock()

	if w == nil {
		return nil
	}

	tmpFile := filename + ".tmp"

	// --- Consistent snapshot under the global shard barrier ---------------
	var snap bytes.Buffer

	s.LockAll()
	// Boundary offset in the old AOF. Every write that completed before the
	// barrier was acquired has already flushed its command to the file.
	startOffset := int64(0)
	if fi, statErr := os.Stat(filename); statErr == nil {
		startOffset = fi.Size()
	}

	var snapshotErr error
	for i := 0; i < NumShards; i++ {
		shard := s.shards[i]
		for key, entry := range shard.data {
			if isExpired(entry.ExpiresAt) {
				continue
			}
			if err := encodeSnapshotEntry(&snap, key, entry); err != nil {
				snapshotErr = err
				break
			}
		}
		if snapshotErr != nil {
			break
		}
	}
	s.UnlockAll()

	if snapshotErr != nil {
		return fmt.Errorf("failed to encode AOF snapshot: %w", snapshotErr)
	}

	// --- Write the snapshot to the temporary file --------------------------
	f, err := os.Create(tmpFile)
	if err != nil {
		// Common failure injection: "<aof>.tmp" exists as a directory or the
		// directory is unwritable. The live AOF and writer are untouched.
		return fmt.Errorf("failed to create temp AOF file %s: %w", tmpFile, err)
	}

	bw := bufio.NewWriter(f)
	if _, err := bw.Write(snap.Bytes()); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to write AOF snapshot: %w", err)
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to flush temp AOF file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to sync temp AOF file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to close temp AOF file: %w", err)
	}

	// --- Finalize: delta merge + atomic swap under the append lock ----------
	s.aofSwapMu.Lock()
	defer s.aofSwapMu.Unlock()

	old := s.aof
	if old == nil || old != w {
		// The AOF was detached/closed (e.g. process shutdown) mid-rewrite.
		_ = os.Remove(tmpFile)
		return fmt.Errorf("AOF writer changed during rewrite; aborting swap")
	}

	// Close the old writer first. Close is idempotent, flushes any buffered
	// data and stops the everysec fsync goroutine. All appends that passed
	// through logAOF have already completed because they hold aofSwapMu for
	// the whole LogOperation call.
	if err := old.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("failed to close current AOF: %w", err)
	}

	// Copy exactly the post-snapshot delta from the old journal into the
	// compacted temp file.
	if err := appendFileRange(tmpFile, filename, startOffset); err != nil {
		_ = os.Remove(tmpFile)
		// The old AOF file is still intact at filename (rename has not
		// happened). Reopen a writer so the store keeps logging.
		if newW, reopenErr := NewAOFWriter(filename, policy); reopenErr == nil {
			s.aof = newW
		}
		return fmt.Errorf("failed to merge rewrite delta: %w", err)
	}

	if err := os.Rename(tmpFile, filename); err != nil {
		_ = os.Remove(tmpFile)
		if newW, reopenErr := NewAOFWriter(filename, policy); reopenErr == nil {
			s.aof = newW
		}
		return fmt.Errorf("failed to rename temp AOF file: %w", err)
	}

	newW, err := NewAOFWriter(filename, policy)
	if err != nil {
		// The renamed compacted file is already in place and valid; only the
		// writer handle failed. Surface the error but do not corrupt state.
		return fmt.Errorf("failed to reopen AOF file after rename: %w", err)
	}
	s.aof = newW

	slog.Info("aof rewrite swapped new journal",
		"path", filename,
		"snapshot_bytes", snap.Len(),
		"delta_offset", startOffset,
		"component", "aof")
	return nil
}

// encodeSnapshotEntry writes the full-state reconstruction commands for one
// key into buf. A leading DEL makes the reconstruction safe even when the
// resulting AOF is replayed on top of a pre-existing RDB baseline: the old
// key state is removed before the compacted state is rebuilt.
func encodeSnapshotEntry(buf *bytes.Buffer, key string, entry *Entry) error {
	write := func(cmd []string) error {
		_, err := buf.Write(resp.FormatCommand(cmd))
		return err
	}

	// Remove any prior state for the key so cumulative structures (lists)
	// cannot duplicate when replayed over an older baseline.
	if err := write([]string{"DEL", key}); err != nil {
		return err
	}

	switch v := entry.Value.(type) {
	case string:
		return write(setAOFCommand(key, v, entry.ExpiresAt))
	case int64:
		return write(setAOFCommand(key, strconv.FormatInt(v, 10), entry.ExpiresAt))
	case int:
		return write(setAOFCommand(key, strconv.FormatInt(int64(v), 10), entry.ExpiresAt))
	case *Hash:
		fields := v.GetFields()
		for field, val := range fields {
			if err := write([]string{"HSET", key, field, val}); err != nil {
				return err
			}
		}
		if entry.ExpiresAt != nil {
			// Hashes do not carry TTL in this store's command model; the
			// entry-level expiry is preserved via a PEXPIREAT after rebuild.
			return write([]string{"PEXPIREAT", key, strconv.FormatInt(entry.ExpiresAt.UnixMilli(), 10)})
		}
		return nil
	case *List:
		elements := v.GetElements()
		if len(elements) > 0 {
			cmd := make([]string, 0, 2+len(elements))
			cmd = append(cmd, "RPUSH", key)
			cmd = append(cmd, elements...)
			if err := write(cmd); err != nil {
				return err
			}
		}
		if entry.ExpiresAt != nil {
			return write([]string{"PEXPIREAT", key, strconv.FormatInt(entry.ExpiresAt.UnixMilli(), 10)})
		}
		return nil
	default:
		// Unknown value type: the DEL above already removed it from the
		// snapshot stream; nothing else to encode.
		slog.Warn("aof rewrite: skipping unsupported value type", "key", key, "type", fmt.Sprintf("%T", entry.Value))
		return nil
	}
}

// appendFileRange appends the bytes of src starting at offset to dst (opened
// in append mode) and syncs dst.
func appendFileRange(dst, src string, offset int64) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source aof for delta: %w", err)
	}
	defer in.Close()

	if _, err := in.Seek(offset, io.SeekStart); err != nil {
		return fmt.Errorf("seek delta offset %d: %w", offset, err)
	}

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return fmt.Errorf("open temp aof for delta append: %w", err)
	}
	defer out.Close()

	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("copy delta bytes: %w", err)
	}
	if err := out.Sync(); err != nil {
		return fmt.Errorf("sync delta append: %w", err)
	}
	return nil
}
