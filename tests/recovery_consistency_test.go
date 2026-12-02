package test

// End-to-end tests for startup recovery and background AOF rewrite
// consistency, covering acceptance A1-A7 from the task specification:
//
//	A1 RDB+AOF recovery equals the last successful pre-shutdown state
//	A2 Absolute TTL preservation across downtime; expired keys do not revive
//	A3 Writes arriving during recovery are not lost or replayed over
//	A4 Corrupt/truncated AOF tail is skipped with an explicit offset report
//	A5 Concurrent writes during BGREWRITEAOF survive the rewrite
//	A6 Rewrite failure leaves the old AOF loadable and writes keep working
//	A7 TCP and HTTP writes to the same key agree after restart

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hoangNguyenDev3/kache/pubsub"
	"github.com/hoangNguyenDev3/kache/resp"
	"github.com/hoangNguyenDev3/kache/server"
	"github.com/hoangNguyenDev3/kache/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rc2MustRESP encodes a command as a RESP array of bulk strings, avoiding
// hand-counted bulk lengths in tests.
func rc2MustRESP(args ...string) string {
	return string(resp.FormatCommand(args))
}

type rc2Paths struct {
	dir string
	rdb string
	aof string
}

func rc2NewPaths(t *testing.T) rc2Paths {
	t.Helper()
	dir := t.TempDir()
	return rc2Paths{
		dir: dir,
		rdb: filepath.Join(dir, "dump.rdb"),
		aof: filepath.Join(dir, "appendonly.aof"),
	}
}

func rc2NewStore(p rc2Paths) *store.Store {
	return store.New(&store.StoreConfig{
		RDBPath:    p.rdb,
		AOFPath:    p.aof,
		GCInterval: -1, // deterministic tests: no background expiry race
	})
}

// rc2StartTCP starts a RESP server backed by s on a random port and returns
// the address plus an idempotent stop function.
func rc2StartTCP(t *testing.T, s *store.Store) (string, func()) {
	t.Helper()
	tcpCfg := &server.Config{ClientTimeout: 30 * time.Second}
	tcpServer := server.NewTCPServer(s, tcpCfg, pubsub.New())

	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	require.NoError(t, tcpServer.Start(addr))
	require.Eventually(t, func() bool {
		conn, dialErr := net.Dial("tcp", addr)
		if dialErr != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 2*time.Second, 20*time.Millisecond)

	var once sync.Once
	stop := func() { once.Do(func() { _ = tcpServer.Stop() }) }
	t.Cleanup(stop)
	return addr, stop
}

// rc2StartHTTP starts the real Gin HTTP server (not a recorder) on a random
// port and returns the base URL plus an idempotent stop function.
func rc2StartHTTP(t *testing.T, s *store.Store) (string, func()) {
	t.Helper()
	httpServer := server.NewHTTPServer(s, "")

	listener, err := net.Listen("tcp", ":0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())

	go func() {
		_ = httpServer.Start(addr)
	}()

	base := "http://" + addr
	require.Eventually(t, func() bool {
		resp, getErr := http.Get(base + "/health")
		if getErr != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 20*time.Millisecond)

	var once sync.Once
	stop := func() {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = httpServer.Shutdown(ctx)
		})
	}
	t.Cleanup(stop)
	return base, stop
}

func rc2HTTPPostJSONString(t *testing.T, base, key, value string) int {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, base+"/v1/kv/"+key, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func rc2HTTPGetKV(t *testing.T, base, key string) (int, string) {
	t.Helper()
	resp, err := http.Get(base + "/v1/kv/" + key)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var payload map[string]interface{}
	_ = json.Unmarshal(raw, &payload)
	value, _ := payload["value"].(string)
	return resp.StatusCode, value
}

// rc2Reload restores a fresh store from the RDB+AOF pair using the exact
// production orchestrator and returns it.
func rc2Reload(t *testing.T, p rc2Paths, policy store.FsyncPolicy) *store.Store {
	t.Helper()
	s2 := rc2NewStore(p)
	report, err := s2.RecoverPersistence(p.rdb, p.aof, true, true, policy)
	require.NoError(t, err)
	require.NotNil(t, report)
	require.True(t, report.AOFWriterEnabled)
	return s2
}

// ---------------------------------------------------------------------------
// A1: RDB + AOF recovery equals the last successful pre-shutdown write.
// ---------------------------------------------------------------------------

func TestRecovery_RDBAndAOFMatchesLastWrite(t *testing.T) {
	p := rc2NewPaths(t)

	s1 := rc2NewStore(p)
	require.NoError(t, s1.EnableAOF(p.aof, store.FsyncAlways))

	require.NoError(t, s1.Set("str-key", "hello-value", nil))
	for i := 0; i < 3; i++ {
		n, err := s1.Incr("counter")
		require.NoError(t, err)
		assert.Equal(t, int64(i+1), n)
	}
	created, err := s1.HSet("hash-key", "field1", "v1")
	require.NoError(t, err)
	assert.True(t, created)
	_, err = s1.HSet("hash-key", "field2", "v2")
	require.NoError(t, err)
	_, err = s1.RPush("list-key", "a", "b", "c")
	require.NoError(t, err)
	_, err = s1.LPush("list-key", "z")
	require.NoError(t, err) // list order: z,a,b,c

	longDeadline := time.Now().Add(30 * time.Second)
	require.NoError(t, s1.Set("ttl-key", "expiring", &longDeadline))

	// Quiesced shutdown snapshot: SaveRDB records the AOF boundary marker.
	require.NoError(t, s1.SaveRDB(p.rdb))
	s1.Stop()

	time.Sleep(150 * time.Millisecond) // simulated downtime

	s2 := rc2Reload(t, p, store.FsyncAlways)
	defer s2.Stop()

	got, err := s2.Get("str-key")
	require.NoError(t, err)
	assert.Equal(t, "hello-value", got)

	counter, err := s2.Get("counter")
	require.NoError(t, err)
	assert.Equal(t, int64(3), counter) // no double replay of INCR over RDB

	h1, err := s2.HGet("hash-key", "field1")
	require.NoError(t, err)
	assert.Equal(t, "v1", h1)
	h2, err := s2.HGet("hash-key", "field2")
	require.NoError(t, err)
	assert.Equal(t, "v2", h2)

	elems, err := s2.LRange("list-key", 0, -1)
	require.NoError(t, err)
	assert.Equal(t, []string{"z", "a", "b", "c"}, elems)

	ttl := s2.TTL("ttl-key")
	assert.True(t, ttl > 25*time.Second && ttl <= 30*time.Second, "ttl after recovery = %v", ttl)
	gotTTL, err := s2.Get("ttl-key")
	require.NoError(t, err)
	assert.Equal(t, "expiring", gotTTL)

	report := s2.AOFRecoveryReport()
	require.NotNil(t, report)
	assert.Greater(t, report.BoundaryOffset, int64(0), "RDB base marker boundary should be recorded")

	// A second lifecycle cycle: writes after recovery are persisted and a
	// further snapshot/restart still converges to the newest state.
	require.NoError(t, s2.Set("after-restart", "new-write", nil))
	require.NoError(t, s2.SaveRDB(p.rdb))
	s2.Stop()

	s3 := rc2Reload(t, p, store.FsyncAlways)
	defer s3.Stop()

	got, err = s3.Get("str-key")
	require.NoError(t, err)
	assert.Equal(t, "hello-value", got)
	got, err = s3.Get("after-restart")
	require.NoError(t, err)
	assert.Equal(t, "new-write", got)
	counter, err = s3.Get("counter")
	require.NoError(t, err)
	assert.Equal(t, int64(3), counter)
	elems, err = s3.LRange("list-key", 0, -1)
	require.NoError(t, err)
	assert.Equal(t, []string{"z", "a", "b", "c"}, elems)
}

// ---------------------------------------------------------------------------
// A2: TTL remaining time is preserved across downtime; expired keys die.
// ---------------------------------------------------------------------------

func TestRecovery_TTLPreservedAcrossDowntime(t *testing.T) {
	t.Run("AOF-only absolute deadlines", func(t *testing.T) {
		p := rc2NewPaths(t)
		s1 := rc2NewStore(p)
		require.NoError(t, s1.EnableAOF(p.aof, store.FsyncAlways))

		longDeadline := time.Now().Add(5 * time.Second)
		require.NoError(t, s1.Set("ttl-long", "keep", &longDeadline))

		// Short TTL through the real TCP protocol (SET ... EX 1).
		tcpAddr, stopTCP := rc2StartTCP(t, s1)
		resp := sendCommand(t, tcpAddr, rc2MustRESP("SET", "ttl-short", "gone", "EX", "1"))
		assert.Equal(t, byte('+'), resp.Type)
		assert.Equal(t, "OK", resp.Str)
		stopTCP()

		remainLong := s1.TTL("ttl-long")
		remainShort := s1.TTL("ttl-short")
		assert.True(t, remainLong > 4*time.Second)
		assert.True(t, remainShort > 500*time.Millisecond && remainShort <= time.Second)

		s1.Stop() // no RDB snapshot -> AOF is the only recovery source

		// Downtime longer than the short TTL but shorter than the long one.
		time.Sleep(1600 * time.Millisecond)

		s2 := rc2NewStore(p)
		require.NoError(t, s2.LoadAOF(p.aof))
		require.NoError(t, s2.EnableAOF(p.aof, store.FsyncAlways))
		defer s2.Stop()

		ttlLong := s2.TTL("ttl-long")
		// Expected remaining ≈ remainLong - 1.6s (plus small recovery cost).
		assert.True(t, ttlLong > 2500*time.Millisecond && ttlLong <= 5*time.Second,
			"long TTL drifted: remain-at-shutdown=%v after-downtime=%v", remainLong, ttlLong)
		val, err := s2.Get("ttl-long")
		require.NoError(t, err)
		assert.Equal(t, "keep", val)

		assert.Equal(t, -2*time.Second, s2.TTL("ttl-short"), "expired key must not be revived")
		_, err = s2.Get("ttl-short")
		assert.Error(t, err)
	})

	t.Run("RDB plus AOF composition", func(t *testing.T) {
		p := rc2NewPaths(t)
		s1 := rc2NewStore(p)
		require.NoError(t, s1.EnableAOF(p.aof, store.FsyncAlways))

		shortDeadline := time.Now().Add(800 * time.Millisecond)
		require.NoError(t, s1.Set("ttl-short", "gone", &shortDeadline))
		longDeadline := time.Now().Add(10 * time.Second)
		require.NoError(t, s1.Set("ttl-long", "keep", &longDeadline))
		pastDeadline := time.Now().Add(-2 * time.Second)
		require.NoError(t, s1.Set("ttl-past", "dead", &pastDeadline))

		require.NoError(t, s1.SaveRDB(p.rdb))
		s1.Stop()

		time.Sleep(1200 * time.Millisecond)

		s2 := rc2Reload(t, p, store.FsyncAlways)
		defer s2.Stop()

		ttlLong := s2.TTL("ttl-long")
		assert.True(t, ttlLong > 7*time.Second && ttlLong <= 10*time.Second, "ttl-long=%v", ttlLong)
		_, err := s2.Get("ttl-long")
		assert.NoError(t, err)

		assert.Equal(t, -2*time.Second, s2.TTL("ttl-short"))
		_, err = s2.Get("ttl-short")
		assert.Error(t, err)

		assert.Equal(t, -2*time.Second, s2.TTL("ttl-past"))
		_, err = s2.Get("ttl-past")
		assert.Error(t, err)

		// KEYS must not list any expired key.
		keys := s2.Keys("*")
		assert.NotContains(t, keys, "ttl-short")
		assert.NotContains(t, keys, "ttl-past")
		assert.Contains(t, keys, "ttl-long")
	})

	t.Run("legacy relative EX entries remain readable", func(t *testing.T) {
		p := rc2NewPaths(t)
		legacy := rc2MustRESP("SET", "legacy", "old") +
			rc2MustRESP("SET", "legacy-ex", "v", "EX", "30")
		require.NoError(t, os.WriteFile(p.aof, []byte(legacy), 0644))

		s := rc2NewStore(p)
		require.NoError(t, s.LoadAOF(p.aof))
		defer s.Stop()

		v, err := s.Get("legacy")
		require.NoError(t, err)
		assert.Equal(t, "old", v)
		ttl := s.TTL("legacy-ex")
		assert.True(t, ttl > 25*time.Second && ttl <= 30*time.Second, "legacy EX ttl=%v", ttl)
	})
}

// ---------------------------------------------------------------------------
// A3: writes arriving while recovery is in flight win and are not lost.
// ---------------------------------------------------------------------------

func TestRecovery_ConcurrentWriteDuringReplay(t *testing.T) {
	p := rc2NewPaths(t)

	s1 := rc2NewStore(p)
	require.NoError(t, s1.EnableAOF(p.aof, store.FsyncAlways))
	require.NoError(t, s1.Set("race-key", "stale-replayed-value", nil))
	s1.Stop()

	s2 := rc2NewStore(p)

	// Hold the recovery barrier open, exactly as a long recovery epoch would.
	s2.BeginRecovery()

	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		// This call blocks inside the recovery barrier until EndRecovery.
		_ = s2.Set("race-key", "concurrent-write-wins", nil)
	}()

	// Give the writer time to reach the barrier wait. Even if it has not
	// reached it yet, the barrier semantics still order it after replay.
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, s2.LoadAOF(p.aof)) // nested epoch; replays stale value
	require.NoError(t, s2.EnableAOF(p.aof, store.FsyncAlways))
	s2.EndRecovery()

	select {
	case <-writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent write did not complete after recovery ended")
	}

	v, err := s2.Get("race-key")
	require.NoError(t, err)
	assert.Equal(t, "concurrent-write-wins", v, "late write must not be overwritten by replay")

	// The late write was appended to the new AOF and survives another reload.
	s2.Stop()

	s3 := rc2NewStore(p)
	require.NoError(t, s3.LoadAOF(p.aof))
	defer s3.Stop()
	v, err = s3.Get("race-key")
	require.NoError(t, err)
	assert.Equal(t, "concurrent-write-wins", v)
}

func TestRecovery_ConcurrentWritesStress(t *testing.T) {
	p := rc2NewPaths(t)

	// Build a sizeable journal so replay has a non-trivial window.
	s1 := rc2NewStore(p)
	require.NoError(t, s1.EnableAOF(p.aof, store.FsyncNo))
	const preKeys = 1000
	for i := 0; i < preKeys; i++ {
		require.NoError(t, s1.Set(fmt.Sprintf("pre-%04d", i), fmt.Sprintf("pre-val-%d", i), nil))
	}
	s1.Stop()

	s2 := rc2NewStore(p)
	s2.BeginRecovery()

	const writers = 8
	const perWriter = 100
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				key := fmt.Sprintf("late-%d-%d", wid, i)
				val := fmt.Sprintf("late-val-%d-%d", wid, i)
				_ = s2.Set(key, val, nil)
			}
		}(w)
	}

	time.Sleep(50 * time.Millisecond)

	// Drive the production orchestrator as a nested recovery epoch.
	recDone := make(chan *store.RecoveryReport, 1)
	go func() {
		rep, _ := s2.RecoverPersistence(p.rdb, p.aof, false, true, store.FsyncNo)
		recDone <- rep
	}()

	select {
	case <-recDone:
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not finish")
	}
	s2.EndRecovery()

	wg.Wait()

	// Pre-existing journal keys survived replay.
	for i := 0; i < preKeys; i++ {
		v, err := s2.Get(fmt.Sprintf("pre-%04d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("pre-val-%d", i), v)
	}
	// Every late write survived and won over any replay of the same key.
	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			key := fmt.Sprintf("late-%d-%d", w, i)
			v, err := s2.Get(key)
			require.NoError(t, err, "missing late key %s", key)
			assert.Equal(t, fmt.Sprintf("late-val-%d-%d", w, i), v)
		}
	}
	s2.Stop()
}

// ---------------------------------------------------------------------------
// A4: corrupt/truncated AOF tail is skipped with an explicit position.
// ---------------------------------------------------------------------------

func TestRecovery_CorruptAOFtailSkippedWithPosition(t *testing.T) {
	t.Run("appended incomplete RESP fragment", func(t *testing.T) {
		p := rc2NewPaths(t)
		s1 := rc2NewStore(p)
		require.NoError(t, s1.EnableAOF(p.aof, store.FsyncAlways))
		require.NoError(t, s1.Set("good1", "v1", nil))
		require.NoError(t, s1.Set("good2", "v2", nil))
		_, err := s1.HSet("hash-good", "field", "hv")
		require.NoError(t, err)
		s1.Stop()

		before, err := os.Stat(p.aof)
		require.NoError(t, err)
		goodSize := before.Size()

		// Append an incomplete RESP array (truncated bulk string header/data).
		f, err := os.OpenFile(p.aof, os.O_WRONLY|os.O_APPEND, 0644)
		require.NoError(t, err)
		_, err = f.WriteString("*3\r\n$3\r\nSET\r\n$9\r\nbrokenkey\r\n$")
		require.NoError(t, err)
		require.NoError(t, f.Close())

		// Capture slog output to verify the skip position is reported.
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		oldDefault := slog.Default()
		slog.SetDefault(logger)
		defer slog.SetDefault(oldDefault)

		s2 := rc2NewStore(p)
		report, loadErr := s2.LoadAOFWithReport(p.aof)
		require.NoError(t, loadErr, "corrupt tail must not fail startup")
		defer s2.Stop()

		require.NotNil(t, report)
		assert.True(t, report.Corrupt)
		assert.Equal(t, 1, report.SkippedEntries)
		require.Len(t, report.SkippedOffsets, 1)
		assert.Equal(t, goodSize, report.SkippedOffsets[0], "skip offset must point at damaged tail start")

		v, err := s2.Get("good1")
		require.NoError(t, err)
		assert.Equal(t, "v1", v)
		v, err = s2.Get("good2")
		require.NoError(t, err)
		assert.Equal(t, "v2", v)
		hv, err := s2.HGet("hash-good", "field")
		require.NoError(t, err)
		assert.Equal(t, "hv", hv)

		logOutput := logBuf.String()
		lower := strings.ToLower(logOutput)
		assert.Contains(t, lower, "offset")
		assert.Contains(t, lower, "corrupt")
		assert.Contains(t, logOutput, strconv.FormatInt(goodSize, 10), "log must contain the skipped byte position")
	})

	t.Run("truncated last command", func(t *testing.T) {
		p := rc2NewPaths(t)
		s1 := rc2NewStore(p)
		require.NoError(t, s1.EnableAOF(p.aof, store.FsyncAlways))
		require.NoError(t, s1.Set("keep1", "a", nil))
		require.NoError(t, s1.Set("keep2", "b", nil))
		require.NoError(t, s1.Set("doomed", "this-command-is-cut-in-half", nil))
		s1.Stop()

		fi, err := os.Stat(p.aof)
		require.NoError(t, err)
		require.NoError(t, os.Truncate(p.aof, fi.Size()-25))

		s2 := rc2NewStore(p)
		report, err := s2.LoadAOFWithReport(p.aof)
		require.NoError(t, err)
		defer s2.Stop()

		assert.True(t, report.Corrupt)
		assert.NotEmpty(t, report.SkippedOffsets)

		v, err := s2.Get("keep1")
		require.NoError(t, err)
		assert.Equal(t, "a", v)
		v, err = s2.Get("keep2")
		require.NoError(t, err)
		assert.Equal(t, "b", v)
	})

	t.Run("garbage in the middle resyncs to later commands", func(t *testing.T) {
		p := rc2NewPaths(t)
		good := rc2MustRESP("SET", "before", "1") +
			"XXXX-not-resp-garbage\r\n" +
			rc2MustRESP("SET", "after", "2")
		require.NoError(t, os.WriteFile(p.aof, []byte(good), 0644))

		s := rc2NewStore(p)
		report, err := s.LoadAOFWithReport(p.aof)
		require.NoError(t, err)
		defer s.Stop()

		assert.True(t, report.Corrupt)
		v, err := s.Get("before")
		require.NoError(t, err)
		assert.Equal(t, "1", v)
		v, err = s.Get("after")
		require.NoError(t, err)
		assert.Equal(t, "2", v, "commands after middle corruption must still load")
	})
}

// ---------------------------------------------------------------------------
// A5: BGREWRITEAOF concurrent with writes loses nothing.
// ---------------------------------------------------------------------------

func TestRewrite_ConcurrentWritesNotLost(t *testing.T) {
	p := rc2NewPaths(t)
	s := rc2NewStore(p)
	require.NoError(t, s.EnableAOF(p.aof, store.FsyncAlways))
	defer s.Stop()

	const writers = 8
	const perWriter = 150
	const incrPerWriter = 100

	var wg sync.WaitGroup

	// Unique-key writers (fixed count so every asserted key is definitely
	// written; the rewrite overlaps them via goroutine scheduling).
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				key := fmt.Sprintf("rw-%d-%d", wid, i)
				val := fmt.Sprintf("rv-%d-%d", wid, i)
				_ = s.Set(key, val, nil)
			}
		}(w)
	}
	// Shared counter writers (cumulative commands exercise delta correctness).
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < incrPerWriter; i++ {
				_, _ = s.Incr("rw-counter")
			}
		}()
	}

	// Run the rewrite concurrently with the writers. Regardless of the exact
	// interleaving, the barrier snapshot + delta merge must preserve every
	// write.
	rewriteErr := make(chan error, 1)
	go func() {
		rewriteErr <- s.RewriteAOF()
	}()

	wg.Wait()

	select {
	case err := <-rewriteErr:
		require.NoError(t, err, "rewrite failed")
	case <-time.After(60 * time.Second):
		t.Fatal("rewrite did not finish")
	}

	// In-memory state is complete.
	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			key := fmt.Sprintf("rw-%d-%d", w, i)
			v, err := s.Get(key)
			require.NoError(t, err, "missing in-memory key %s", key)
			assert.Equal(t, fmt.Sprintf("rv-%d-%d", w, i), v)
		}
	}
	counter, err := s.Get("rw-counter")
	require.NoError(t, err)
	assert.Equal(t, int64(writers*incrPerWriter), counter)

	// Stop and reload the rewritten AOF from scratch: every concurrent write
	// must be present in the compacted journal + delta.
	s.Stop()

	s2 := rc2NewStore(p)
	require.NoError(t, s2.LoadAOF(p.aof))
	defer s2.Stop()

	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			key := fmt.Sprintf("rw-%d-%d", w, i)
			v, err := s2.Get(key)
			require.NoError(t, err, "missing recovered key %s", key)
			assert.Equal(t, fmt.Sprintf("rv-%d-%d", w, i), v)
		}
	}
	counter2, err := s2.Get("rw-counter")
	require.NoError(t, err)
	assert.Equal(t, int64(writers*incrPerWriter), counter2,
		"counter after rewrite+reload must equal all concurrent INCRs")

	// The rewritten file must itself be a valid, loadable AOF (report clean).
	report := s2.AOFRecoveryReport()
	assert.False(t, report.Corrupt)
}

func TestRewrite_BackgroundCompletionChannel(t *testing.T) {
	p := rc2NewPaths(t)
	s := rc2NewStore(p)
	require.NoError(t, s.EnableAOF(p.aof, store.FsyncNo))
	for i := 0; i < 100; i++ {
		require.NoError(t, s.Set(fmt.Sprintf("bg-%d", i), fmt.Sprintf("bv-%d", i), nil))
	}

	done := s.RewriteAOFBackground()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("background rewrite did not complete")
	}
	assert.NoError(t, s.LastRewriteError())

	require.NoError(t, s.Set("after-bg-rewrite", "present", nil))
	s.Stop()

	s2 := rc2NewStore(p)
	require.NoError(t, s2.LoadAOF(p.aof))
	defer s2.Stop()
	for i := 0; i < 100; i++ {
		v, err := s2.Get(fmt.Sprintf("bg-%d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("bv-%d", i), v)
	}
	v, err := s2.Get("after-bg-rewrite")
	require.NoError(t, err)
	assert.Equal(t, "present", v)
}

// ---------------------------------------------------------------------------
// A6: rewrite failure keeps the old AOF loadable and writes continue.
// ---------------------------------------------------------------------------

func TestRewrite_FailurePreservesOldAOFAndWrites(t *testing.T) {
	p := rc2NewPaths(t)
	s := rc2NewStore(p)
	require.NoError(t, s.EnableAOF(p.aof, store.FsyncAlways))
	defer s.Stop()

	for i := 0; i < 50; i++ {
		require.NoError(t, s.Set(fmt.Sprintf("keep-%d", i), fmt.Sprintf("val-%d", i), nil))
	}

	// Inject a failure at temp-file creation: "<aof>.tmp" is a directory.
	tmpPath := p.aof + ".tmp"
	require.NoError(t, os.Mkdir(tmpPath, 0755))

	err := s.RewriteAOF()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "temp AOF")

	// The old AOF remains fully loadable.
	s2 := rc2NewStore(p)
	require.NoError(t, s2.LoadAOF(p.aof))
	for i := 0; i < 50; i++ {
		v, err := s2.Get(fmt.Sprintf("keep-%d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("val-%d", i), v)
	}
	s2.Stop()

	// The live store keeps accepting writes after the failed rewrite.
	require.NoError(t, s.Set("after-failure", "still-writable", nil))
	v, err := s.Get("after-failure")
	require.NoError(t, err)
	assert.Equal(t, "still-writable", v)

	// Remove the injection; a subsequent rewrite succeeds and preserves all
	// data including the write that happened after the failure.
	require.NoError(t, os.RemoveAll(tmpPath))
	require.NoError(t, s.RewriteAOF())

	for i := 0; i < 50; i++ {
		v, err := s.Get(fmt.Sprintf("keep-%d", i))
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("val-%d", i), v)
	}
	v, err = s.Get("after-failure")
	require.NoError(t, err)
	assert.Equal(t, "still-writable", v)

	s.Stop()

	s3 := rc2NewStore(p)
	require.NoError(t, s3.LoadAOF(p.aof))
	defer s3.Stop()
	for i := 0; i < 50; i++ {
		v, err := s3.Get(fmt.Sprintf("keep-%d", i))
		require.NoError(t, err, "recovered keep-%d", i)
		assert.Equal(t, fmt.Sprintf("val-%d", i), v)
	}
	v, err = s3.Get("after-failure")
	require.NoError(t, err)
	assert.Equal(t, "still-writable", v)
}

// ---------------------------------------------------------------------------
// A7: TCP and HTTP writes to the same key agree after restart.
// ---------------------------------------------------------------------------

func TestRecovery_TCPAndHTTPCrossEntryConsistency(t *testing.T) {
	p := rc2NewPaths(t)
	s := rc2NewStore(p)
	require.NoError(t, s.EnableAOF(p.aof, store.FsyncAlways))
	defer s.Stop()

	tcpAddr, stopTCP := rc2StartTCP(t, s)
	httpBase, stopHTTP := rc2StartHTTP(t, s)

	// Same key written through both entries; HTTP is the last writer.
	resp := sendCommand(t, tcpAddr, rc2MustRESP("SET", "cross", "tcp-value"))
	assert.Equal(t, byte('+'), resp.Type)
	assert.Equal(t, "OK", resp.Str)

	code := rc2HTTPPostJSONString(t, httpBase, "cross", "http-value")
	assert.Equal(t, http.StatusOK, code)

	// Distinct keys per entry.
	resp = sendCommand(t, tcpAddr, rc2MustRESP("SET", "tcp-only", "tcp-only-val"))
	assert.Equal(t, byte('+'), resp.Type)
	assert.Equal(t, "OK", resp.Str)

	assert.Equal(t, http.StatusOK, rc2HTTPPostJSONString(t, httpBase, "http-only", "http-only-val"))

	// TTL key via TCP EXPIRE (HTTP KV has no TTL field).
	resp = sendCommand(t, tcpAddr, rc2MustRESP("EXPIRE", "tcp-only", "60"))
	assert.Equal(t, byte(':'), resp.Type)
	assert.Equal(t, int64(1), resp.Int)

	// Quiesce both entries and persist.
	stopTCP()
	stopHTTP()
	require.NoError(t, s.SaveRDB(p.rdb))
	s.Stop()

	// Restart through the production chain and bring both entries back.
	s2 := rc2Reload(t, p, store.FsyncAlways)
	defer s2.Stop()

	tcp2, stopTCP2 := rc2StartTCP(t, s2)
	defer stopTCP2()
	httpBase2, stopHTTP2 := rc2StartHTTP(t, s2)
	defer stopHTTP2()

	// The shared key has the HTTP-written final value on both entries.
	resp = sendCommand(t, tcp2, rc2MustRESP("GET", "cross"))
	assert.Equal(t, byte('$'), resp.Type)
	assert.Equal(t, "http-value", resp.Str, "TCP must read the value last written via HTTP")

	code, hv := rc2HTTPGetKV(t, httpBase2, "cross")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "http-value", hv, "HTTP must read the same final value")

	// TCP-only key is visible through HTTP and retains its TTL.
	code, hv = rc2HTTPGetKV(t, httpBase2, "tcp-only")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "tcp-only-val", hv)
	resp = sendCommand(t, tcp2, rc2MustRESP("TTL", "tcp-only"))
	assert.Equal(t, byte(':'), resp.Type)
	assert.True(t, resp.Int > 0 && resp.Int <= 60, "ttl=%d", resp.Int)

	// HTTP-only key is visible through TCP.
	resp = sendCommand(t, tcp2, rc2MustRESP("GET", "http-only"))
	assert.Equal(t, byte('$'), resp.Type)
	assert.Equal(t, "http-only-val", resp.Str)

	// Writing the same key from both entries after restart also converges and
	// survives another recovery.
	resp = sendCommand(t, tcp2, rc2MustRESP("SET", "cross", "tcp-new"))
	assert.Equal(t, "OK", resp.Str)
	assert.Equal(t, http.StatusOK, rc2HTTPPostJSONString(t, httpBase2, "cross", "http-new"))

	stopTCP2()
	stopHTTP2()
	require.NoError(t, s2.SaveRDB(p.rdb))
	s2.Stop()

	s3 := rc2Reload(t, p, store.FsyncAlways)
	defer s3.Stop()
	tcp3, stopTCP3 := rc2StartTCP(t, s3)
	defer stopTCP3()
	httpBase3, stopHTTP3 := rc2StartHTTP(t, s3)
	defer stopHTTP3()

	resp = sendCommand(t, tcp3, rc2MustRESP("GET", "cross"))
	assert.Equal(t, byte('$'), resp.Type)
	assert.Equal(t, "http-new", resp.Str)
	code, hv = rc2HTTPGetKV(t, httpBase3, "cross")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "http-new", hv)
}
