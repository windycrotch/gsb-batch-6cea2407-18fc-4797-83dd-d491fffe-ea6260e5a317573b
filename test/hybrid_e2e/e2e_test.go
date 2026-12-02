package hybride2e

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chainbound/apollo/chainservice"
	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/hybrid"
	"github.com/chainbound/apollo/output"
	apolloTypes "github.com/chainbound/apollo/types"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gorilla/websocket"
)

const transferABIJSON = `[
  {
    "type": "event",
    "name": "Transfer",
    "inputs": [
      {"name": "from", "type": "address", "indexed": true},
      {"name": "to", "type": "address", "indexed": true},
      {"name": "value", "type": "uint256", "indexed": false}
    ],
    "anonymous": false
  }
]`

const transferSchemaHCL = `
start_block = 1

query transfers {
  chain = "ethereum"

  contract {
    address = "0x000000000000000000000000000000000000dEaD"
    abi = "transfer.abi.json"

    event Transfer {
      outputs = ["from", "to", "value"]
    }
  }

  save {
    block = blocknumber
    tx_hash = tx_hash
    from_addr = from
    to_addr = to
    amount = value
  }
}
`

var transferTopic = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

var (
	mockFrom     = common.HexToAddress("0x1111111111111111111111111111111111111111")
	mockTo       = common.HexToAddress("0x2222222222222222222222222222222222222222")
	mockContract = common.HexToAddress("0x000000000000000000000000000000000000dEaD")
)

// mockChain is a minimal JSON-RPC EVM node used by the e2e tests. It serves
// eth_blockNumber / eth_getLogs / eth_getBlockByNumber over HTTP and (optionally)
// WebSocket, plus eth_subscribe notifications over WS.
type mockChain struct {
	mu sync.Mutex

	head uint64
	logs map[uint64][]types.Log // block -> logs
	// failGetLogs is the number of eth_getLogs calls that must return a
	// JSON-RPC error before succeeding (shard-retry injection).
	failGetLogs  int64
	getLogsCalls int64

	wsUpgrader websocket.Upgrader
	wsConns    []*mockWSConn
	subs       map[string]*mockSub
	subSeq     int
}

type mockWSConn struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	chain   *mockChain
}

type mockSub struct {
	id   string
	conn *mockWSConn
}

func newMockChain(seedBlocks []uint64) *mockChain {
	m := &mockChain{
		head:       0,
		logs:       map[uint64][]types.Log{},
		subs:       map[string]*mockSub{},
		wsUpgrader: websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }},
	}
	for _, b := range seedBlocks {
		m.addTransferLog(b, b*1000)
	}
	return m
}

func (m *mockChain) addTransferLog(block uint64, value uint64) types.Log {
	data := common.LeftPadBytes(new(big.Int).SetUint64(value).Bytes(), 32)
	log := types.Log{
		Address:     mockContract,
		Topics:      []common.Hash{transferTopic, mockFrom.Hash(), mockTo.Hash()},
		Data:        data,
		BlockNumber: block,
		TxHash:      common.BytesToHash([]byte(fmt.Sprintf("tx-%d", block))),
		TxIndex:     0,
		BlockHash:   m.blockHash(block),
		Index:       0,
	}
	m.mu.Lock()
	m.logs[block] = append(m.logs[block], log)
	if block > m.head {
		m.head = block
	}
	m.mu.Unlock()
	return log
}

func (m *mockChain) blockHash(block uint64) common.Hash {
	return common.BytesToHash([]byte(fmt.Sprintf("mock-block-%d", block)))
}

func (m *mockChain) header(block uint64) *types.Header {
	n := new(big.Int).SetUint64(block)
	return &types.Header{
		ParentHash:  common.BytesToHash([]byte("parent-hash")),
		UncleHash:   types.EmptyUncleHash,
		Coinbase:    mockContract,
		Root:        common.BytesToHash([]byte("state-root")),
		TxHash:      common.BytesToHash([]byte("tx-root")),
		ReceiptHash: common.BytesToHash([]byte("receipt-root")),
		Bloom:       types.Bloom{},
		Difficulty:  big.NewInt(0),
		Number:      n,
		GasLimit:    10_000_000,
		GasUsed:     0,
		Time:        uint64(1700000000 + block*12),
		Extra:       []byte{},
		MixDigest:   common.BytesToHash([]byte("mix")),
		Nonce:       types.BlockNonce{0, 0, 0, 0, 0, 0, 0, 1},
	}
}

// rpcError is a JSON-RPC error envelope payload.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// dispatch handles one JSON-RPC request and returns the result/error. It does
// not handle eth_subscribe (WS only).
func (m *mockChain) dispatch(req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "eth_blockNumber":
		m.mu.Lock()
		h := m.head
		m.mu.Unlock()
		return hexutil.Uint64(h), nil

	case "eth_getBlockByNumber":
		var params []json.RawMessage
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
			return nil, &rpcError{Code: -32602, Message: "bad params"}
		}
		var blockRef string
		if err := json.Unmarshal(params[0], &blockRef); err != nil {
			return nil, &rpcError{Code: -32602, Message: "bad block ref"}
		}
		block, err := parseBlockRef(blockRef, m.head)
		if err != nil {
			return nil, &rpcError{Code: -32602, Message: err.Error()}
		}
		return m.header(block), nil

	case "eth_getLogs":
		var params []json.RawMessage
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
			return nil, &rpcError{Code: -32602, Message: "bad params"}
		}
		var filt struct {
			FromBlock *string          `json:"fromBlock"`
			ToBlock   *string          `json:"toBlock"`
			Address   []common.Address `json:"address"`
			Topics    [][]common.Hash  `json:"topics"`
		}
		if err := json.Unmarshal(params[0], &filt); err != nil {
			return nil, &rpcError{Code: -32602, Message: "bad filter: " + err.Error()}
		}

		// Failure injection (shard retry scenario).
		if atomic.LoadInt64(&m.failGetLogs) > 0 {
			atomic.AddInt64(&m.failGetLogs, -1)
			atomic.AddInt64(&m.getLogsCalls, 1)
			return nil, &rpcError{Code: -32000, Message: "mock node unavailable"}
		}
		atomic.AddInt64(&m.getLogsCalls, 1)

		from := uint64(0)
		to := uint64(^uint64(0))
		if filt.FromBlock != nil {
			v, err := hexutil.DecodeUint64(*filt.FromBlock)
			if err == nil {
				from = v
			}
		}
		if filt.ToBlock != nil {
			v, err := hexutil.DecodeUint64(*filt.ToBlock)
			if err == nil {
				to = v
			}
		}

		m.mu.Lock()
		var out []types.Log
		for block, logs := range m.logs {
			if block < from || block > to {
				continue
			}
			for _, log := range logs {
				if len(filt.Address) > 0 {
					match := false
					for _, a := range filt.Address {
						if a == log.Address {
							match = true
						}
					}
					if !match {
						continue
					}
				}
				if len(filt.Topics) > 0 && len(filt.Topics[0]) > 0 {
					if len(log.Topics) == 0 || log.Topics[0] != filt.Topics[0][0] {
						continue
					}
				}
				out = append(out, log)
			}
		}
		m.mu.Unlock()
		if out == nil {
			out = []types.Log{}
		}
		return out, nil

	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
}

func parseBlockRef(ref string, head uint64) (uint64, error) {
	if ref == "latest" || ref == "pending" {
		return head, nil
	}
	v, err := hexutil.DecodeUint64(ref)
	if err != nil {
		return 0, err
	}
	return v, nil
}

// ServeHTTP implements the HTTP JSON-RPC endpoint.
func (m *mockChain) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/ws" {
		m.serveWS(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeRPC(w, rpcResponse{JSONRPC: "2.0", Error: &rpcError{Code: -32700, Message: "parse error"}})
		return
	}
	result, rpcErr := m.dispatch(req)
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}
	if rpcErr != nil {
		resp.Error = rpcErr
		resp.Result = nil
	}
	writeRPC(w, resp)
}

func writeRPC(w http.ResponseWriter, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// serveWS upgrades and runs a WebSocket JSON-RPC connection.
func (m *mockChain) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := m.wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	wc := &mockWSConn{conn: conn, chain: m}
	m.mu.Lock()
	m.wsConns = append(m.wsConns, wc)
	m.mu.Unlock()

	go func() {
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var req rpcRequest
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}

			if req.Method == "eth_subscribe" {
				var params []json.RawMessage
				_ = json.Unmarshal(req.Params, &params)
				m.mu.Lock()
				m.subSeq++
				id := fmt.Sprintf("0x%x", m.subSeq)
				m.subs[id] = &mockSub{id: id, conn: wc}
				m.mu.Unlock()
				wc.writeJSON(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: id})
				continue
			}

			if req.Method == "eth_unsubscribe" {
				wc.writeJSON(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: true})
				continue
			}

			result, rpcErr := m.dispatch(req)
			resp := rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result}
			if rpcErr != nil {
				resp.Error = rpcErr
				resp.Result = nil
			}
			wc.writeJSON(resp)
		}
	}()
}

func (wc *mockWSConn) writeJSON(v any) {
	wc.writeMu.Lock()
	defer wc.writeMu.Unlock()
	_ = wc.conn.WriteJSON(v)
}

// pushLog sends an eth_subscription notification for log on every active sub
// of this connection.
func (wc *mockWSConn) pushLog(log types.Log) {
	env := map[string]any{
		"jsonrpc": "2.0",
		"method":  "eth_subscription",
		"params": map[string]any{
			"subscription": "0x1",
			"result":       log,
		},
	}
	wc.writeJSON(env)
}

// closeAllConns closes every WS connection (used by tests to force reconnect).
func (m *mockChain) closeAllConns() {
	m.mu.Lock()
	conns := append([]*mockWSConn(nil), m.wsConns...)
	m.mu.Unlock()
	for _, wc := range conns {
		_ = wc.conn.Close()
	}
}

func (m *mockChain) wsConnectionCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.wsConns)
}

func (m *mockChain) wsConnSnapshot() []*mockWSConn {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*mockWSConn(nil), m.wsConns...)
}

func (m *mockChain) subscribeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.subs)
}

// ---- test harness ---------------------------------------------------------

type e2eEnv struct {
	t       *testing.T
	confDir string
	workDir string
	server  *httptest.Server
	chain   *mockChain
	svc     *chainservice.ChainService
	out     *output.OutputHandler
	schema  *dsl.DynamicSchema
	q       *dsl.QuerySchema
}

func setupE2E(t *testing.T, useWS bool, failGetLogs int64, pollInterval time.Duration) *e2eEnv {
	t.Helper()

	confDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(confDir, "transfer.abi.json"), []byte(transferABIJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(confDir, "schema.hcl"), []byte(transferSchemaHCL), 0o644); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(oldWd) })

	chain := newMockChain([]uint64{2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20})
	atomic.StoreInt64(&chain.failGetLogs, failGetLogs)

	server := httptest.NewServer(chain)
	t.Cleanup(server.Close)

	rpcURL := server.URL
	if useWS {
		rpcURL = "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"
	}

	schema, err := dsl.NewSchema(confDir)
	if err != nil {
		t.Fatalf("NewSchema: %v", err)
	}
	if len(schema.QuerySchemas) != 1 {
		t.Fatalf("want 1 query, got %d", len(schema.QuerySchemas))
	}
	q := schema.QuerySchemas[0]

	svc := chainservice.NewChainService(30*time.Second, 100000, 50, map[apolloTypes.Chain]string{
		apolloTypes.ETHEREUM: rpcURL,
	})
	if pollInterval > 0 {
		svc.SetPollInterval(pollInterval)
	}

	// Use a background context for dial/block resolution so the setup helper
	// returning does not cancel the shared RPC client.
	if _, err := svc.Connect(context.Background(), apolloTypes.ETHEREUM); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := svc.PrepareQueryBlocks(context.Background(), schema, q); err != nil {
		t.Fatalf("PrepareQueryBlocks: %v", err)
	}

	out := output.NewOutputHandler().WithCsv(output.NewCsvHandler())
	out.RegisterColumnOrder(q.Name, q.SaveColumns())
	t.Cleanup(func() { _ = out.Close() })

	return &e2eEnv{
		t: t, confDir: confDir, workDir: workDir, server: server,
		chain: chain, svc: svc, out: out, schema: schema, q: q,
	}
}

// e2eCommitter mirrors main.queryCommitter but for a single query.
type e2eCommitter struct {
	schema *dsl.DynamicSchema
	svc    *chainservice.ChainService
	out    *output.OutputHandler
	q      *dsl.QuerySchema
}

func (c *e2eCommitter) Commit(ctx context.Context, rec hybrid.Record) error {
	cr, ok := rec.Value.(*apolloTypes.CallResult)
	if !ok {
		return fmt.Errorf("bad record type %T", rec.Value)
	}
	save, err := c.schema.EvalSaveQuery(c.q, c.svc, *cr)
	if err != nil {
		return err
	}
	if save == nil {
		return nil
	}
	return c.out.HandleResultWithMeta(ctx, c.q.Name, save, output.WriteMeta{Key: rec.Key})
}

func (e *e2eEnv) runRunner(opts hybrid.Options, store hybrid.CheckpointStore) (context.Context, context.CancelFunc, chan error) {
	src, err := chainservice.NewHybridSource(e.svc, e.q)
	if err != nil {
		e.t.Fatalf("NewHybridSource: %v", err)
	}
	runner := hybrid.NewQueryRunner(e.q.Name, uint64(e.q.StartBlock), uint64(e.q.EndBlock), src,
		&e2eCommitter{schema: e.schema, svc: e.svc, out: e.out, q: e.q}, opts, store)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- runner.Run(ctx) }()
	return ctx, cancel, errCh
}

func readCSVRecords(t *testing.T, path string) [][]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	records, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	return records
}

func waitForCSVBlock(t *testing.T, workDir, query string, block uint64, timeout time.Duration) [][]string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	path := filepath.Join(workDir, query+".csv")
	for time.Now().Before(deadline) {
		if f, err := os.Open(path); err == nil {
			records, err := csv.NewReader(f).ReadAll()
			_ = f.Close()
			if err == nil {
				if len(records) >= 2 {
					for _, r := range records[1:] {
						if len(r) > 0 && r[0] == fmt.Sprintf("%d", block) {
							return records
						}
					}
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("block %d not found in CSV within %s", block, timeout)
	return nil
}

func csvBlockSet(t *testing.T, path string) map[string]int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	records, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]int{}
	for _, r := range records[1:] {
		if len(r) > 0 {
			set[r[0]]++
		}
	}
	return set
}

// TestHybridE2E_HTTP_Polling_ShardRetry_CSV drives the real adapter over HTTP
// (polling fallback), injects getLogs failures that force a shard-level retry,
// advances the chain after backfill and asserts exactly-once CSV output with a
// stable schema-defined header.
func TestHybridE2E_HTTP_Polling_ShardRetry_CSV(t *testing.T) {
	env := setupE2E(t, false, 12, 50*time.Millisecond)

	stateDir := filepath.Join(env.workDir, "state")
	store, err := hybrid.NewFileCheckpointStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	opts := hybrid.DefaultOptions()
	opts.ShardBlocks = 5
	opts.MaxShardRetries = 3
	opts.ShardRetryBackoff = time.Millisecond
	opts.MaxReconnects = 2
	opts.ReconnectBackoff = time.Millisecond

	_, cancel, errCh := env.runRunner(opts, store)
	defer cancel()

	// Backfill covers seeded blocks 2..20 (start_block=1, head=20).
	waitForCSVBlock(t, env.workDir, "transfers", 20, 15*time.Second)

	// The failure injection must have caused retried getLogs traffic.
	if atomic.LoadInt64(&env.chain.getLogsCalls) < 5 {
		t.Fatalf("expected adaptive/retry getLogs calls, got %d", env.chain.getLogsCalls)
	}

	// Advance the chain with blocks 21..25; the HTTP polling live phase picks
	// them up through the same shard fetch path.
	for b := uint64(21); b <= 25; b++ {
		env.chain.addTransferLog(b, b*1000)
	}
	waitForCSVBlock(t, env.workDir, "transfers", 25, 15*time.Second)

	// Give the pipeline a moment to settle, then shut down gracefully.
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if err != nil && err != context.Canceled {
			t.Fatalf("runner error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not stop on cancel")
	}

	if err := env.out.Close(); err != nil {
		t.Fatal(err)
	}

	// Header must be exactly the save-block declaration order.
	records := readCSVRecords(t, filepath.Join(env.workDir, "transfers.csv"))
	wantHeader := []string{"block", "tx_hash", "from_addr", "to_addr", "amount"}
	if strings.Join(records[0], ",") != strings.Join(wantHeader, ",") {
		t.Fatalf("CSV header = %v, want %v", records[0], wantHeader)
	}

	// Every seeded block 2..25 must appear exactly once (24 rows).
	blocks := csvBlockSet(t, filepath.Join(env.workDir, "transfers.csv"))
	if len(blocks) != 24 {
		t.Fatalf("distinct blocks = %d, want 24 (counts: %v)", len(blocks), blocks)
	}
	for b := uint64(2); b <= 25; b++ {
		key := fmt.Sprintf("%d", b)
		if blocks[key] != 1 {
			t.Errorf("block %s written %d times, want exactly 1", key, blocks[key])
		}
	}

	// Checkpoint file must exist and record progress.
	if _, err := os.Stat(filepath.Join(stateDir, "transfers.checkpoint.json")); err != nil {
		t.Errorf("checkpoint file missing: %v", err)
	}
}

// TestHybridE2E_WS_Reconnect verifies the real WebSocket subscription path:
// a pushed log is delivered and written, closing the WS connection triggers the
// runner's reconnect/catch-up loop, a fresh subscription is established, the
// gap is filled via eth_getLogs and no block is duplicated in the CSV.
func TestHybridE2E_WS_Reconnect(t *testing.T) {
	env := setupE2E(t, true, 0, 0)

	opts := hybrid.DefaultOptions()
	opts.ShardBlocks = 10
	opts.MaxShardRetries = 3
	opts.ShardRetryBackoff = time.Millisecond
	opts.MaxReconnects = 3
	opts.ReconnectBackoff = time.Millisecond

	_, cancel, errCh := env.runRunner(opts, hybrid.NewMemoryCheckpointStore())
	defer cancel()

	// Backfill seeds blocks 2..20 via eth_getLogs over the WS connection.
	waitForCSVBlock(t, env.workDir, "transfers", 20, 15*time.Second)

	conns := env.chain.wsConnSnapshot()
	if len(conns) != 1 {
		t.Fatalf("expected exactly 1 WS connection at subscribe time, got %d", len(conns))
	}

	// Live push of a brand-new block 21 through eth_subscription.
	log21 := env.chain.addTransferLog(21, 21000)
	conns[0].pushLog(log21)
	waitForCSVBlock(t, env.workDir, "transfers", 21, 15*time.Second)

	// Advance two more blocks, then sever the WebSocket to force reconnect.
	env.chain.addTransferLog(22, 22000)
	env.chain.addTransferLog(23, 23000)
	env.chain.closeAllConns()

	// The reconnect round catches up [21,23] and re-subscribes; block 23 must
	// appear (block 21 is the overlap and must be deduped).
	waitForCSVBlock(t, env.workDir, "transfers", 23, 20*time.Second)

	// Give the reconnect subscription a moment to be registered.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if env.chain.wsConnectionCount() >= 2 && env.chain.subscribeCount() >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got := env.chain.wsConnectionCount(); got < 2 {
		t.Errorf("expected reconnect to open a second WS connection, got %d", got)
	}
	if got := env.chain.subscribeCount(); got < 2 {
		t.Errorf("expected at least 2 eth_subscribe calls, got %d", got)
	}

	// Shutdown gracefully.
	cancel()
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("runner ended with unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not stop after cancel")
	}

	if err := env.out.Close(); err != nil {
		t.Fatal(err)
	}

	blocks := csvBlockSet(t, filepath.Join(env.workDir, "transfers.csv"))
	// Seeded 2..20 (19) + live/reconnect 21..23 (3) = 22 distinct blocks.
	if len(blocks) != 22 {
		t.Fatalf("distinct blocks = %d, want 22; counts: %v", len(blocks), blocks)
	}
	for b := uint64(2); b <= 23; b++ {
		key := fmt.Sprintf("%d", b)
		if blocks[key] != 1 {
			t.Errorf("block %s written %d times, want exactly 1", key, blocks[key])
		}
	}
}
