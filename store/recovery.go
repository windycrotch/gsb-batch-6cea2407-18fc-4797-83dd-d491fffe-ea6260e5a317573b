package store

// Startup recovery orchestration and corruption-tolerant AOF replay.
//
// Recovery order (kept compatible with the historical boot sequence):
//  1. Load the RDB snapshot (absolute expiry timestamps are preserved).
//  2. Replay the AOF journal on top. Entries written by the current Kache
//     version encode expiry as an absolute Unix-millisecond deadline
//     (PXAT), so wall-clock time spent while the process was down is taken
//     into account and keys that expired during downtime are not revived.
//  3. Attach a fresh AOF writer so subsequent mutations are appended.
//
// A recovery barrier makes every public mutating operation wait while a
// recovery epoch is active. Writes that arrive while recovery is running are
// therefore applied strictly AFTER replay finishes (and are logged to the
// newly attached AOF), so they are neither lost nor overwritten by stale
// replay commands.
//
// A truncated or otherwise damaged AOF tail is skipped: the loader reports
// the exact byte offset of the damaged entry, logs it, and continues with the
// rest of the file. Corruption never makes startup fail.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hoangNguyenDev3/kache/resp"
)

// aofRDBBaseMarker is the first argument of a synthetic AOF entry appended
// immediately after a successful RDB snapshot. It marks the journal boundary:
// every AOF entry at or before the marker is already represented by the RDB
// file, so recovery replays only entries after the last marker.
const aofRDBBaseMarker = "__KACHE_RDB_BASE__"

// recoveryBarrier is a re-entrant (depth-counted) write barrier. While at
// least one recovery epoch is active, mutating Store operations block in
// Wait until the outermost epoch ends.
type recoveryBarrier struct {
	mu    sync.Mutex
	depth int
	done  chan struct{}
}

func newRecoveryBarrier() *recoveryBarrier {
	return &recoveryBarrier{}
}

// Begin opens a recovery epoch. Nested Begin calls are supported and must be
// paired with the same number of End calls.
func (b *recoveryBarrier) Begin() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.depth == 0 {
		b.done = make(chan struct{})
	}
	b.depth++
}

// End closes the outermost recovery epoch, unblocking waiting writers.
func (b *recoveryBarrier) End() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.depth == 0 {
		return
	}
	b.depth--
	if b.depth == 0 && b.done != nil {
		close(b.done)
		b.done = nil
	}
}

// Wait blocks while a recovery epoch is active. It returns immediately when
// recovery is not in progress.
func (b *recoveryBarrier) Wait() {
	if b == nil {
		return
	}
	b.mu.Lock()
	ch := b.done
	active := b.depth > 0
	b.mu.Unlock()
	if active && ch != nil {
		<-ch
	}
}

// recoveryWait is the Store-level entry point for mutating operations.
func (s *Store) recoveryWait() {
	if s.recovery != nil {
		s.recovery.Wait()
	}
}

// AOFLoadReport describes the result of loading an AOF file.
type AOFLoadReport struct {
	// Path is the AOF file that was loaded.
	Path string `json:"path"`
	// ParsedCommands is the number of well-formed command arrays seen.
	ParsedCommands int `json:"parsed_commands"`
	// ReplayedCommands is the number of commands applied to the store.
	ReplayedCommands int `json:"replayed_commands"`
	// SkippedEntries is the number of damaged entries that were skipped.
	SkippedEntries int `json:"skipped_entries"`
	// SkippedOffsets are absolute file byte offsets where damaged entries
	// started, in encounter order.
	SkippedOffsets []int64 `json:"skipped_offsets"`
	// Corrupt is true when at least one damaged/truncated entry was found.
	Corrupt bool `json:"corrupt"`
	// BoundaryOffset is the byte offset after the last RDB-base marker;
	// entries before it are already covered by the RDB snapshot.
	BoundaryOffset int64 `json:"boundary_offset"`
	// Errors contains human-readable descriptions of skipped damage.
	Errors []string `json:"errors,omitempty"`
}

// RDBLoadReport describes the result of loading an RDB file.
type RDBLoadReport struct {
	Path  string `json:"path"`
	Keys  int    `json:"keys"`
	Error string `json:"error,omitempty"`
}

// RecoveryReport summarizes a full RDB+AOF recovery run.
type RecoveryReport struct {
	RDB              *RDBLoadReport `json:"rdb,omitempty"`
	AOF              *AOFLoadReport `json:"aof,omitempty"`
	AOFWriterEnabled bool           `json:"aof_writer_enabled"`
}

// AOFRecoveryReport returns the report of the most recent AOF load (or nil).
func (s *Store) AOFRecoveryReport() *AOFLoadReport {
	return s.aofReport.Load()
}

// BeginRecovery opens a recovery epoch. Public mutating operations block until
// the matching EndRecovery call. RecoverPersistence uses this internally; it
// is also exported so callers (and tests) can drive the recovery sequence
// manually while writes are arriving.
func (s *Store) BeginRecovery() {
	s.recovery.Begin()
}

// EndRecovery closes the outermost recovery epoch and unblocks waiting writes.
func (s *Store) EndRecovery() {
	s.recovery.End()
}

// RecoverPersistence runs the complete startup recovery sequence under the
// recovery barrier: RDB load, tolerant AOF replay, then AOF writer attach.
//
// It is the recommended entry point for server boot and for tests that want
// to exercise the exact production recovery chain. It never aborts the
// process on a damaged AOF tail; problems are captured in the returned
// report and logged.
func (s *Store) RecoverPersistence(rdbPath, aofPath string, rdbEnabled, aofEnabled bool, policy FsyncPolicy) (*RecoveryReport, error) {
	report := &RecoveryReport{}

	s.recovery.Begin()
	defer s.recovery.End()

	if rdbEnabled && rdbPath != "" {
		keys, err := s.loadRDBFile(rdbPath)
		report.RDB = &RDBLoadReport{Path: rdbPath, Keys: keys}
		if err != nil {
			report.RDB.Error = err.Error()
			slog.Warn("rdb recovery failed; continuing with AOF", "path", rdbPath, "error", err)
		}
	}

	if aofEnabled && aofPath != "" {
		aofReport, err := s.loadAOFFile(aofPath)
		report.AOF = aofReport
		if aofReport != nil {
			s.aofReport.Store(aofReport)
		}
		if err != nil {
			slog.Warn("aof recovery open failed", "path", aofPath, "error", err)
		}
		if aofReport != nil && aofReport.Corrupt {
			slog.Warn("AOF recovery skipped corrupted or truncated entries; startup continues",
				"path", aofPath,
				"skipped_entries", aofReport.SkippedEntries,
				"skipped_offsets", aofReport.SkippedOffsets,
				"component", "aof")
		}

		if enableErr := s.EnableAOF(aofPath, policy); enableErr != nil {
			report.AOFWriterEnabled = false
			slog.Error("failed to enable AOF writer after recovery", "path", aofPath, "error", enableErr)
			return report, enableErr
		}
		report.AOFWriterEnabled = true
	}

	slog.Info("persistence recovery complete",
		"rdb_keys", rdbKeys(report),
		"aof_commands", aofReplayed(report),
		"aof_skipped", aofSkipped(report),
		"component", "recovery")

	return report, nil
}

func rdbKeys(r *RecoveryReport) int {
	if r != nil && r.RDB != nil {
		return r.RDB.Keys
	}
	return 0
}

func aofReplayed(r *RecoveryReport) int {
	if r != nil && r.AOF != nil {
		return r.AOF.ReplayedCommands
	}
	return 0
}

func aofSkipped(r *RecoveryReport) int {
	if r != nil && r.AOF != nil {
		return r.AOF.SkippedEntries
	}
	return 0
}

// LoadAOF replays operations from the AOF file to reconstruct the store
// state. It is the backward-compatible entry point used by the historical
// boot sequence and by existing callers.
//
// Unlike the previous implementation, a damaged or truncated tail does not
// return an error: the damaged entry is skipped at its reported offset and
// replay continues. A missing file is treated as an empty journal.
func (s *Store) LoadAOF(filename string) error {
	s.recovery.Begin()
	defer s.recovery.End()

	report, err := s.loadAOFFile(filename)
	if report != nil {
		s.aofReport.Store(report)
	}
	if err != nil {
		return err
	}
	if report != nil && report.Corrupt {
		slog.Warn("aof file loaded with skipped damaged entries",
			"path", filename,
			"commands", report.ReplayedCommands,
			"skipped_offsets", report.SkippedOffsets,
			"component", "aof")
	} else {
		slog.Info("aof file loaded", "commands", report.ReplayedCommands, "path", filename, "component", "aof")
	}
	return nil
}

// LoadAOFWithReport behaves like LoadAOF but returns the detailed load report,
// including the byte offsets of any skipped damaged entries.
func (s *Store) LoadAOFWithReport(filename string) (*AOFLoadReport, error) {
	s.recovery.Begin()
	defer s.recovery.End()

	report, err := s.loadAOFFile(filename)
	if report != nil {
		s.aofReport.Store(report)
	}
	return report, err
}

// countingReader counts bytes read from the underlying reader.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// loadAOFFile parses and replays the AOF. It performs a marker-boundary scan
// first so that entries already contained in the RDB snapshot are not
// re-applied (which would double-count cumulative commands such as INCR or
// list pushes), then replays the remaining entries with corruption tolerance.
func (s *Store) loadAOFFile(filename string) (*AOFLoadReport, error) {
	report := &AOFLoadReport{Path: filename}

	file, err := os.Open(filename)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return report, nil
		}
		return report, fmt.Errorf("failed to open AOF file: %w", err)
	}
	defer file.Close()

	boundary := findRDBBaseBoundary(file)
	report.BoundaryOffset = boundary

	if _, err := file.Seek(boundary, io.SeekStart); err != nil {
		return report, fmt.Errorf("failed to seek AOF after boundary scan: %w", err)
	}

	cr := &countingReader{r: file, n: boundary}
	reader := bufio.NewReader(cr)

	fileSize := int64(-1)
	if fi, statErr := file.Stat(); statErr == nil {
		fileSize = fi.Size()
	}

	for {
		entryStart := cr.n - int64(reader.Buffered())

		value, parseErr := resp.Parse(reader)
		if parseErr != nil {
			if errors.Is(parseErr, io.EOF) && entryStart >= fileSize {
				// Clean end of file exactly at a command boundary.
				break
			}
			if errors.Is(parseErr, io.EOF) && fileSize < 0 {
				// Could not stat the file; treat EOF as clean to avoid
				// false corruption reports on unusual filesystems.
				break
			}

			// The parser may have consumed part of the damaged entry; the
			// entry start captured before parsing is the reported position.
			offset := entryStart
			if offset < boundary {
				offset = cr.n - int64(reader.Buffered())
			}
			report.Corrupt = true
			report.SkippedEntries++
			report.SkippedOffsets = append(report.SkippedOffsets, offset)
			msg := fmt.Sprintf("damaged AOF entry at byte offset %d: %v", offset, parseErr)
			report.Errors = append(report.Errors, msg)
			slog.Warn("AOF entry corrupted or truncated; skipping damaged portion and continuing recovery",
				"path", filename,
				"offset", offset,
				"error", parseErr,
				"component", "aof")

			// Try to resynchronize at the next plausible RESP array header
			// strictly after the damaged entry start.
			next, found := findNextArrayHeader(file, offset)
			if !found {
				slog.Warn("AOF tail damage has no resynchronization point; recovery stops at skipped offset",
					"path", filename, "offset", offset, "component", "aof")
				break
			}
			if _, err := file.Seek(next, io.SeekStart); err != nil {
				break
			}
			cr.n = next
			reader = bufio.NewReader(cr)
			continue
		}

		if value.Type != resp.Array || len(value.Array) == 0 {
			continue
		}

		args := make([]string, len(value.Array))
		for i, v := range value.Array {
			args[i] = v.Str
		}
		if args[0] == aofRDBBaseMarker {
			continue
		}

		report.ParsedCommands++
		s.applyReplayCommand(args)
		report.ReplayedCommands++
	}

	return report, nil
}

// findRDBBaseBoundary scans the AOF for the last RDB-base marker and returns
// the byte offset immediately after it. A parse error stops the scan; markers
// are always written as complete entries before any later tail damage.
func findRDBBaseBoundary(file *os.File) int64 {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	cr := &countingReader{r: file}
	reader := bufio.NewReader(cr)
	boundary := int64(0)

	for {
		value, err := resp.Parse(reader)
		if err != nil {
			break
		}
		end := cr.n - int64(reader.Buffered())
		if value.Type == resp.Array && len(value.Array) > 0 && value.Array[0].Str == aofRDBBaseMarker {
			boundary = end
		}
	}
	return boundary
}

// findNextArrayHeader scans from offset for the next line that looks like a
// valid RESP array header ("*<digits>\r\n") starting strictly after the
// failed entry's own header position semantics handled by the caller passing
// the damaged entry start: the header at `from` itself is skipped.
func findNextArrayHeader(file *os.File, from int64) (int64, bool) {
	if _, err := file.Seek(from, io.SeekStart); err != nil {
		return 0, false
	}
	reader := bufio.NewReader(file)
	offset := from

	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if isArrayHeaderLine(line) && offset > from {
				return offset, true
			}
			offset += int64(len(line))
		}
		if err != nil {
			return 0, false
		}
	}
}

func isArrayHeaderLine(line []byte) bool {
	if len(line) < 4 || line[0] != '*' {
		return false
	}
	if line[len(line)-2] != '\r' || line[len(line)-1] != '\n' {
		return false
	}
	digits := string(line[1 : len(line)-2])
	n, err := strconv.Atoi(digits)
	if err != nil || n < 0 || n > resp.MaxArrayLength {
		return false
	}
	return true
}

// setAOFCommand builds the canonical AOF command for storing a value with an
// optional absolute expiry. Expiry is encoded as PXAT (Unix milliseconds),
// which preserves the exact deadline across restarts and downtime.
func setAOFCommand(key, value string, expiry *time.Time) []string {
	cmd := []string{"SET", key, value}
	if expiry != nil {
		cmd = append(cmd, "PXAT", strconv.FormatInt(expiry.UnixMilli(), 10))
	}
	return cmd
}

// parseReplayExpiry extracts an absolute deadline from a replayed SET command
// suffix. The returned bool is false when the expiry option is absent. When
// the deadline is absolute and already in the past, expired is true.
func parseReplayExpiry(args []string) (expiry *time.Time, hasExpiry, expired bool) {
	for i := 3; i+1 < len(args); i += 2 {
		option := strings.ToUpper(args[i])
		arg := args[i+1]
		switch option {
		case "PXAT":
			ms, err := strconv.ParseInt(arg, 10, 64)
			if err != nil {
				continue
			}
			t := time.UnixMilli(ms)
			return &t, true, time.Now().After(t)
		case "EXAT":
			sec, err := strconv.ParseInt(arg, 10, 64)
			if err != nil {
				continue
			}
			t := time.Unix(sec, 0)
			return &t, true, time.Now().After(t)
		case "PX":
			ms, err := strconv.ParseInt(arg, 10, 64)
			if err != nil || ms <= 0 {
				continue
			}
			t := time.Now().Add(time.Duration(ms) * time.Millisecond)
			return &t, true, false
		case "EX":
			sec, err := strconv.Atoi(arg)
			if err != nil || sec <= 0 {
				continue
			}
			t := time.Now().Add(time.Duration(sec) * time.Second)
			return &t, true, false
		}
	}
	return nil, false, false
}

// applyReplayCommand applies one parsed AOF command directly to the store
// without acquiring the recovery barrier or appending to the AOF. It uses
// shard locks so replay is safe against the background expiry goroutine.
func (s *Store) applyReplayCommand(args []string) {
	if len(args) == 0 {
		return
	}
	cmd := strings.ToUpper(args[0])

	switch cmd {
	case "SET":
		if len(args) < 3 {
			return
		}
		expiry, hasExpiry, expired := parseReplayExpiry(args)
		if hasExpiry && expired {
			// The key's deadline passed during downtime (or the entry was
			// already stale); do not resurrect it.
			s.replayDelete(args[1])
			return
		}
		var exp *time.Time
		if hasExpiry {
			exp = expiry
		}
		s.replaySet(args[1], args[2], exp)

	case "DEL":
		s.replayDelete(args[1:]...)

	case "INCR":
		if len(args) >= 2 {
			s.replayIncr(args[1])
		}

	case "HSET":
		if len(args) >= 4 {
			s.replayHSet(args[1], args[2], args[3])
		}

	case "HDEL":
		if len(args) >= 3 {
			s.replayHDel(args[1], args[2:]...)
		}

	case "LPUSH":
		if len(args) >= 3 {
			s.replayLPush(args[1], args[2:]...)
		}

	case "RPUSH":
		if len(args) >= 3 {
			s.replayRPush(args[1], args[2:]...)
		}

	case "LPOP":
		if len(args) >= 2 {
			s.replayLPop(args[1])
		}

	case "RPOP":
		if len(args) >= 2 {
			s.replayRPop(args[1])
		}

	case "LTRIM":
		if len(args) >= 4 {
			start, _ := strconv.Atoi(args[2])
			stop, _ := strconv.Atoi(args[3])
			s.replayLTrim(args[1], start, stop)
		}

	case "PEXPIREAT":
		if len(args) >= 3 {
			ms, err := strconv.ParseInt(args[2], 10, 64)
			if err == nil {
				t := time.UnixMilli(ms)
				s.replayExpireAt(args[1], &t)
			}
		}

	case "EXPIREAT":
		if len(args) >= 3 {
			sec, err := strconv.ParseInt(args[2], 10, 64)
			if err == nil {
				t := time.Unix(sec, 0)
				s.replayExpireAt(args[1], &t)
			}
		}

	case "EXPIRE":
		if len(args) >= 3 {
			sec, err := strconv.Atoi(args[2])
			if err == nil && sec > 0 {
				t := time.Now().Add(time.Duration(sec) * time.Second)
				s.replayExpireAt(args[1], &t)
			}
		}

	case "PEXPIRE":
		if len(args) >= 3 {
			ms, err := strconv.ParseInt(args[2], 10, 64)
			if err == nil && ms > 0 {
				t := time.Now().Add(time.Duration(ms) * time.Millisecond)
				s.replayExpireAt(args[1], &t)
			}
		}

	case aofRDBBaseMarker:
		// Boundary marker; handled by the boundary scan.

	default:
		slog.Warn("aof replay: unknown command ignored", "command", args[0], "component", "aof")
	}
}

func (s *Store) replaySet(key, value string, expiry *time.Time) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	shard.data[key] = &Entry{Value: value, ExpiresAt: expiry}
}

func (s *Store) replayDelete(keys ...string) {
	for _, key := range keys {
		shard := s.getShard(key)
		shard.mu.Lock()
		delete(shard.data, key)
		shard.mu.Unlock()
	}
}

func (s *Store) replayExpireAt(key string, expiresAt *time.Time) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if entry, ok := shard.data[key]; ok {
		entry.ExpiresAt = expiresAt
	}
}

func (s *Store) replayIncr(key string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	entry, ok := shard.data[key]
	if !ok || isExpired(entry.ExpiresAt) {
		shard.data[key] = &Entry{Value: int64(1)}
		return
	}

	switch v := entry.Value.(type) {
	case int64:
		entry.Value = v + 1
	case int:
		entry.Value = int64(v) + 1
	case string:
		var n int64
		if _, err := fmt.Sscanf(v, "%d", &n); err != nil {
			slog.Warn("aof replay: INCR on non-integer value", "key", key, "value", v)
			return
		}
		entry.Value = n + 1
	default:
		slog.Warn("aof replay: INCR on unsupported type", "key", key, "type", fmt.Sprintf("%T", entry.Value))
	}
}

func (s *Store) replayHSet(key, field, value string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	entry, ok := shard.data[key]
	if !ok {
		h := NewHash()
		h.Fields[field] = value
		shard.data[key] = &Entry{Value: h}
		return
	}
	h, ok := entry.Value.(*Hash)
	if !ok {
		h = NewHash()
		shard.data[key] = &Entry{Value: h}
	}
	h.mu.Lock()
	h.Fields[field] = value
	h.mu.Unlock()
}

func (s *Store) replayHDel(key string, fields ...string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.data[key]
	if !ok {
		return
	}
	h, ok := entry.Value.(*Hash)
	if !ok {
		return
	}
	h.mu.Lock()
	for _, f := range fields {
		delete(h.Fields, f)
	}
	h.mu.Unlock()
}

func (s *Store) replayLPush(key string, values ...string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	var list *List
	entry, ok := shard.data[key]
	if !ok {
		list = NewList()
		shard.data[key] = &Entry{Value: list}
	} else {
		var okType bool
		list, okType = entry.Value.(*List)
		if !okType {
			list = NewList()
			shard.data[key] = &Entry{Value: list}
		}
	}
	list.mu.Lock()
	for _, v := range values {
		list.elements = append([]string{v}, list.elements...)
	}
	list.mu.Unlock()
}

func (s *Store) replayRPush(key string, values ...string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()

	var list *List
	entry, ok := shard.data[key]
	if !ok {
		list = NewList()
		shard.data[key] = &Entry{Value: list}
	} else {
		var okType bool
		list, okType = entry.Value.(*List)
		if !okType {
			list = NewList()
			shard.data[key] = &Entry{Value: list}
		}
	}
	list.mu.Lock()
	list.elements = append(list.elements, values...)
	list.mu.Unlock()
}

func (s *Store) replayLPop(key string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.data[key]
	if !ok {
		return
	}
	list, ok := entry.Value.(*List)
	if !ok || len(list.elements) == 0 {
		delete(shard.data, key)
		return
	}
	list.mu.Lock()
	list.elements = list.elements[1:]
	if len(list.elements) == 0 {
		delete(shard.data, key)
	}
	list.mu.Unlock()
}

func (s *Store) replayRPop(key string) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.data[key]
	if !ok {
		return
	}
	list, ok := entry.Value.(*List)
	if !ok || len(list.elements) == 0 {
		delete(shard.data, key)
		return
	}
	list.mu.Lock()
	list.elements = list.elements[:len(list.elements)-1]
	if len(list.elements) == 0 {
		delete(shard.data, key)
	}
	list.mu.Unlock()
}

func (s *Store) replayLTrim(key string, start, stop int) {
	shard := s.getShard(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	entry, ok := shard.data[key]
	if !ok {
		return
	}
	list, ok := entry.Value.(*List)
	if !ok {
		return
	}
	list.mu.Lock()
	defer list.mu.Unlock()
	length := len(list.elements)
	if length == 0 {
		delete(shard.data, key)
		return
	}
	start = normalizeIndex(start, length)
	stop = normalizeIndex(stop, length)
	start = clamp(start, length)
	stop = clamp(stop, length)
	if start > stop {
		delete(shard.data, key)
		return
	}
	list.elements = append([]string(nil), list.elements[start:stop+1]...)
}
