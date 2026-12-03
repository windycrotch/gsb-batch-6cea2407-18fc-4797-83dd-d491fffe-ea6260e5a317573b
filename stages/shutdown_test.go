package stages

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bgpfix/bgpfix/meta"
	"github.com/bgpfix/bgpfix/msg"
	"github.com/bgpfix/bgpipe/core"
	"github.com/stretchr/testify/require"
)

// This file covers the shutdown/durability contract of the
// read -> limit -> write chain:
//
//   - normal end-of-input publishes exactly the message set limit allowed,
//     with all withdrawn prefixes returning their quota;
//   - a stop request (the same entry point the OS signal handler uses)
//     settles the pipeline to the same consistent set, even while messages
//     are still arriving concurrently;
//   - the target file is a complete, parseable artifact (JSON or gzip) and
//     no *.tmp leftover is visible;
//   - limit counters match the published accepted set after stop.

// sdRecorder is a test-only stage inserted right before write. It records
// the sequence numbers of every message that survived limit, giving the test
// an independent oracle for the set write must publish.
type sdRecorder struct {
	*core.StageBase
	mu   sync.Mutex
	seqs []int64
}

func newSdRecorder(base *core.StageBase) core.Stage {
	r := &sdRecorder{StageBase: base}
	base.Options.FilterIn = true
	return r
}

func (r *sdRecorder) Attach() error {
	r.P.OnMsg(r.onMsg, r.Dir, msg.UPDATE)
	return nil
}

func (r *sdRecorder) onMsg(m *msg.Msg) bool {
	r.mu.Lock()
	r.seqs = append(r.seqs, m.Seq)
	r.mu.Unlock()
	return true
}

func (r *sdRecorder) snapshot() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seqs)
}

// sdFeed is a test-only producer that emits a deterministic stream of
// unique UPDATEs as fast as the pipeline can drain them, until Stop cancels it.
// It mirrors the read stage's injection path (own R input, bgpipe JSON).
type sdFeed struct {
	*core.StageBase
	in interface {
		WriteMsg(*msg.Msg) error
	}
}

func newSdFeed(base *core.StageBase) core.Stage {
	f := &sdFeed{StageBase: base}
	base.Options.IsProducer = true
	base.Options.StopTimeout = 5 * time.Second
	return f
}

func (f *sdFeed) Attach() error {
	f.in = f.P.AddInput(meta.DIR_R)
	return nil
}

func sdFeedJSONLine(seq uint64) []byte {
	// unique /24 per seq for the first 65536 messages, all in distinct
	// (or cycling) /16 blocks and 50 cycling origins.
	a := (seq / 256) % 256
	b := seq % 256
	origin := 1000 + int(seq%50)
	return []byte(fmt.Sprintf(
		`["R",%d,"2026-12-03T00:00:00.000","UPDATE",{"reach":["10.%d.%d.0/24"],"attrs":{"ORIGIN":{"flags":"T","value":"IGP"},"ASPATH":{"flags":"T","value":[65000,%d]},"NEXTHOP":{"flags":"T","value":"192.0.2.1"}}},null]`,
		seq, a, b, origin))
}

func (f *sdFeed) Run() error {
	var seq uint64
	for {
		select {
		case <-f.Ctx.Done():
			return context.Cause(f.Ctx)
		default:
		}

		seq++
		m := f.P.GetMsg()
		if err := m.FromJSON(sdFeedJSONLine(seq)); err != nil {
			f.P.PutMsg(m)
			return err
		}
		m.CopyData()
		if err := f.in.WriteMsg(m); err != nil {
			f.P.PutMsg(m)
			return err
		}
	}
}

func (f *sdFeed) Stop() error {
	f.Cancel(core.ErrStageStopped)
	return nil
}

// sdTestRepo adds the test-only stages to the standard repo.
var sdTestRepo = map[string]core.NewStage{
	"slowfeed":   newSdFeed,
	"recorder":   newSdRecorder,
}

// sdHandles lets a test reach a stage instance created inside Run()'s
// Configure without racing b.Stages population.
type sdHandles struct {
	recMu    sync.Mutex
	recorder *sdRecorder
}

func (h *sdHandles) setRecorder(r *sdRecorder) {
	h.recMu.Lock()
	h.recorder = r
	h.recMu.Unlock()
}

func (h *sdHandles) getRecorder() *sdRecorder {
	h.recMu.Lock()
	defer h.recMu.Unlock()
	return h.recorder
}

// startSdPipeline runs a full bgpipe in a goroutine with the given args,
// swapping os.Args the same way the CLI-level tests do. extraRepo may add
// test-only stages (eg. a recorder factory that reports its instance).
func startSdPipeline(t *testing.T, extraRepo map[string]core.NewStage, args ...string) (*core.Bgpipe, <-chan error) {
	t.Helper()
	oldArgs := os.Args
	os.Args = append([]string{"bgpipe", "--log", "disabled"}, args...)
	t.Cleanup(func() { os.Args = oldArgs })

	repos := []map[string]core.NewStage{Repo}
	if extraRepo != nil {
		repos = append(repos, extraRepo)
	}
	b := core.NewBgpipe("test", repos...)
	errCh := make(chan error, 1)
	go func() { errCh <- b.Run() }()
	return b, errCh
}

func startDefaultSdPipeline(t *testing.T, args ...string) (*core.Bgpipe, <-chan error) {
	return startSdPipeline(t, sdTestRepo, args...)
}

func waitSdRun(t *testing.T, errCh <-chan error, timeout time.Duration) {
	t.Helper()
	select {
	case err := <-errCh:
		require.NoError(t, err, "bgpipe Run returned error")
	case <-time.After(timeout):
		t.Fatal("bgpipe Run did not exit within", timeout)
	}
}

func findSdRecorder(b *core.Bgpipe) *sdRecorder {
	for _, s := range b.Stages {
		if s != nil && s.Cmd == "recorder" {
			if r, ok := s.Stage.(*sdRecorder); ok {
				return r
			}
		}
	}
	return nil
}

func findSdLimit(t *testing.T, b *core.Bgpipe) *Limit {
	t.Helper()
	for _, s := range b.Stages {
		if s != nil && s.Cmd == "limit" {
			l, ok := s.Stage.(*Limit)
			require.True(t, ok, "limit stage has unexpected type %T", s.Stage)
			return l
		}
	}
	t.Fatal("limit stage not found")
	return nil
}

// sdReadOutputSeqs parses a bgpipe JSON(-lines) file (optionally gzip) and
// returns the message sequence numbers in file order, plus the number of
// lines that failed JSON parsing.
func sdReadOutputSeqs(t *testing.T, path string) (seqs []int64, badLines int) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()

	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gz, err := gzip.NewReader(f)
		require.NoError(t, err, "output gzip is not a complete valid stream")
		defer gz.Close()
		r = gz
	}

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var arr []json.RawMessage
		if err := json.Unmarshal(line, &arr); err != nil || len(arr) < 2 {
			badLines++
			continue
		}
		var seq int64
		require.NoError(t, json.Unmarshal(arr[1], &seq), "bad seq in %s", line)
		seqs = append(seqs, seq)
	}
	require.NoError(t, sc.Err())
	return seqs, badLines
}

func sdAssertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, e := range entries {
		require.False(t, strings.Contains(e.Name(), ".tmp"),
			"leftover temp/half file in target dir: %s", e.Name())
	}
}

func sdFreeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

// writeShutdownDataset writes the deterministic quota-recovery scenario:
//
//	1-2: announce p1/p2 from origin 200 into one /16 block (caps origin=2,block=2)
//	3:   announce p3 from the same origin/block -> dropped (quota full)
//	4-5: withdraw p1/p2 -> origin/block counters return to zero and are evicted
//	6:   re-announce p3 -> must be accepted again (quota released)
//	7:   withdraw p3 -> everything returns to zero
func sdWriteQuotaDataset(t *testing.T, path string) {
	t.Helper()
	type row struct {
		seq      int
		prefix   string
		origin   uint32
		withdraw bool
	}
	rows := []row{
		{1, "10.0.0.0/24", 200, false},
		{2, "10.0.1.0/24", 200, false},
		{3, "10.0.2.0/24", 200, false},
		{4, "10.0.0.0/24", 0, true},
		{5, "10.0.1.0/24", 0, true},
		{6, "10.0.2.0/24", 200, false},
		{7, "10.0.2.0/24", 0, true},
	}
	var b strings.Builder
	for _, r := range rows {
		if r.withdraw {
			fmt.Fprintf(&b, `["R",%d,"2026-12-03T00:00:00.000","UPDATE",{"unreach":["%s"]},null]`+"\n", r.seq, r.prefix)
		} else {
			fmt.Fprintf(&b, `["R",%d,"2026-12-03T00:00:00.000","UPDATE",{"reach":["%s"],"attrs":{"ASPATH":{"flags":"T","value":[65000,%d]}}},null]`+"\n",
				r.seq, r.prefix, r.origin)
		}
	}
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0644))
}

// TestShutdown_NormalEOF_QuotaRecovery verifies the natural end-of-input path:
// the published set equals the set limit allowed, the dropped message never
// reaches write, withdrawals zero the counters, and a re-announcement reuses
// the released quota.
func TestShutdown_NormalEOF_QuotaRecovery(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "in.json")
	out := filepath.Join(dir, "out.json")
	sdWriteQuotaDataset(t, in)

	b, errCh := startDefaultSdPipeline(t,
		"--", "read", in,
		"--", "limit", "--session", "1000", "--origin", "2", "--block", "2",
		"--", "recorder",
		"--", "write", out,
	)
	waitSdRun(t, errCh, 30*time.Second)

	rec := findSdRecorder(b)
	want := []int64{1, 2, 4, 5, 6, 7}
	require.Equal(t, want, rec.snapshot(), "recorder oracle (messages limit allowed)")

	seqs, bad := sdReadOutputSeqs(t, out)
	require.Equal(t, 0, bad, "output contains unparseable lines")
	require.Equal(t, want, seqs, "published file must match limit's allowed set")
	sdAssertNoTempFiles(t, dir)

	l := findSdLimit(t, b)
	require.Equal(t, 0, l.session.Size(), "session db must be empty after withdrawals")
	require.Equal(t, 0, l.origin.Size(), "origin counters must be zero/evicted after withdrawals")
	require.Equal(t, 0, l.block.Size(), "block counters must be zero/evicted after withdrawals")
}

// TestShutdown_NormalEOF_SessionVolume verifies the EOF path at volume with a
// binding --session cap: only the first K announces survive, while every
// withdrawal is published; the file must equal the recorder oracle exactly.
func TestShutdown_NormalEOF_SessionVolume(t *testing.T) {
	const n, k = 300, 50
	dir := t.TempDir()
	in := filepath.Join(dir, "in.json")
	out := filepath.Join(dir, "out.json")

	var b strings.Builder
	for i := 1; i <= n; i++ {
		p := fmt.Sprintf("10.%d.%d.0/24", (i/256)%256, i%256)
		fmt.Fprintf(&b, `["R",%d,"2026-12-03T00:00:00.000","UPDATE",{"reach":["%s"],"attrs":{"ASPATH":{"flags":"T","value":[65000,%d]}}},null]`+"\n",
			i, p, 1000+i%50)
	}
	for i := 1; i <= n; i++ {
		seq := uint64(n + i)
		p := fmt.Sprintf("10.%d.%d.0/24", (i/256)%256, i%256)
		fmt.Fprintf(&b, `["R",%d,"2026-12-03T00:00:00.000","UPDATE",{"unreach":["%s"]},null]`+"\n", seq, p)
	}
	require.NoError(t, os.WriteFile(in, []byte(b.String()), 0644))

	bg, errCh := startDefaultSdPipeline(t,
		"--", "read", in,
		"--", "limit", "--session", fmt.Sprint(k),
		"--", "recorder",
		"--", "write", out,
	)
	waitSdRun(t, errCh, 60*time.Second)

	want := make([]int64, 0, k+n)
	for i := int64(1); i <= k; i++ {
		want = append(want, i) // accepted announces
	}
	for i := int64(1); i <= n; i++ {
		want = append(want, int64(n)+i) // all withdrawals pass
	}
	require.Equal(t, want, findSdRecorder(bg).snapshot())

	seqs, bad := sdReadOutputSeqs(t, out)
	require.Equal(t, 0, bad)
	require.Equal(t, want, seqs, "file/limit set mismatch at volume")
	sdAssertNoTempFiles(t, dir)

	l := findSdLimit(t, bg)
	require.Equal(t, 0, l.session.Size())
}

// TestShutdown_StopDuringTraffic is the stop-signal + concurrent-arrival
// scenario. A fast producer keeps feeding while the pipeline runs; once a
// known number of messages has passed limit, the test invokes the same
// RequestStop entry the OS signal handler uses. After clean exit the published
// file must be exactly the recorder's allowed set (ordered, contiguous prefix
// of the feed stream), the gzip variant must be a complete valid stream, and
// no temp file may remain.
func TestShutdown_StopDuringTraffic(t *testing.T) {
	cases := []struct {
		name   string
		suffix string
		iters  int
		http   bool
	}{
		{name: "json", suffix: ".json", iters: 4},
		{name: "gzip", suffix: ".json.gz", iters: 2},
		{name: "http-json", suffix: ".json", iters: 1, http: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for iter := 0; iter < tc.iters; iter++ {
				t.Run(fmt.Sprintf("iter%d", iter), func(t *testing.T) {
					dir := t.TempDir()
					out := filepath.Join(dir, "out"+tc.suffix)

					httpPort := 0
					args := []string{"--", "slowfeed",
						"--", "limit", "--session", "100000", "--origin", "100000", "--block", "100000",
						"--", "recorder",
						"--", "write", out}
					if tc.http {
						httpPort = sdFreeTCPPort(t)
						args = append([]string{"--http", fmt.Sprintf("127.0.0.1:%d", httpPort), "--http-open"}, args...)
					}

					// Capture the recorder instance as Run() constructs it,
					// instead of racing b.Stages population.
					handles := &sdHandles{}
					extraRepo := map[string]core.NewStage{
						"slowfeed": newSdFeed,
						"recorder": func(base *core.StageBase) core.Stage {
							r := newSdRecorder(base).(*sdRecorder)
							handles.setRecorder(r)
							return r
						},
					}

					b, errCh := startSdPipeline(t, extraRepo, args...)

					require.Eventually(t, func() bool { return handles.getRecorder() != nil },
						10*time.Second, 5*time.Millisecond, "recorder stage was not constructed")
					rec := handles.getRecorder()

					// wait until traffic has flowed through limit
					require.Eventually(t, func() bool {
						return len(rec.snapshot()) >= 100
					}, 20*time.Second, 2*time.Millisecond, "pipeline did not process traffic")

					if tc.http {
						require.Eventually(t, func() bool {
							resp, err := sdHTTPGet(fmt.Sprintf("http://127.0.0.1:%d/hc", httpPort))
							if err != nil {
								return false
							}
							defer resp.Body.Close()
							return resp.StatusCode == 200
						}, 5*time.Second, 10*time.Millisecond)
					}

					// trigger the coordinated stop (as handleSignals does on SIGINT/SIGTERM)
					stopDone := make(chan struct{})
					go func() {
						b.RequestStop()
						close(stopDone)
					}()
					select {
					case <-stopDone:
					case <-time.After(20 * time.Second):
						t.Fatal("RequestStop hung")
					}
					waitSdRun(t, errCh, 15*time.Second)

					// the recorder oracle and the published file must agree
					got := rec.snapshot()
					seqs, bad := sdReadOutputSeqs(t, out)
					require.Equal(t, 0, bad, "output has unparseable/truncated lines")
					require.Equal(t, got, seqs, "published set != limit allowed set after stop")

					// the drained feed is an ordered contiguous prefix
					require.NotEmpty(t, seqs)
					for i, seq := range seqs {
						require.Equal(t, int64(i+1), seq, "output not an ordered contiguous prefix")
					}
					require.GreaterOrEqual(t, len(seqs), 100)

					sdAssertNoTempFiles(t, dir)

					// limit accounting must match the accepted published set
					l := findSdLimit(t, b)
					require.Equal(t, len(got), l.session.Size(),
						"limit session count %d != allowed messages %d", l.session.Size(), len(got))
				})
			}
		})
	}
}

// sdHTTPGet is a tiny GET helper with a short timeout.
func sdHTTPGet(url string) (*http.Response, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	return client.Get(url)
}
