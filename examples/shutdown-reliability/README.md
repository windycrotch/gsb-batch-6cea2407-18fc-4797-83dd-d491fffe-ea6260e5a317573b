# Shutdown reliability sample: `read → limit → write`

This directory is a reproducible local demonstration and verification harness
for the graceful-shutdown/durability contract of the
[`read`](../../docs/stages/read.md) → [`limit`](../../docs/stages/limit.md) →
[`write`](../../docs/stages/write.md) pipeline.

## The contract

Under **both** normal end-of-input and stop-signal (SIGINT/SIGTERM, Ctrl-C)
shutdown:

1. **Set equality** — the content finally published by `write` is exactly the
   set of messages `limit` finally allowed (messages dropped by
   `--session`/`--origin`/`--block` or length limits never reach the file).
2. **Atomic publication** — the target file is either a complete, valid
   artifact (JSON or compressed) visible at the final path, or it does not
   appear. The default writer streams to a unique `*.tmp` and renames it into
   place only after the compressor/file are closed; `--append`/`--create`
   keep writing the target directly but are fully flushed/closed before the
   stage is considered stopped. No half-written `*.tmp` is left behind after
   a clean stop.
3. **Stop cutoff** — once shutdown starts, the coordinator marks the pipeline
   stopping (`/ready` reports `stopping:true` / HTTP 503), producers are
   stopped first and their inputs drained through `limit → write`, and only
   then is `write` stopped, so in-flight messages settle consistently and
   nothing is written to a closed file.
4. **Withdrawal quota reset** — withdrawn prefixes decrement the session,
   origin and block counters (and evict zeroed counters), so a later
   re-announcement gets its quota back.
5. **Clean exit with `--http`** — `/ready` reflects not-ready during
   finalization and the process exits 0 after the drain/publish completes.

The implementation is in `core/bgpipe.go` (`RequestStop` coordinator),
`core/http.go` (`/ready` stopping gate), `stages/write.go` (drain + tracked
close/publish), `stages/read.go` (stop-induced source errors are clean), and
`stages/limit.go` (unchanged accounting; exercised end-to-end).

## Run it

Requirements: Go 1.26+ (the module's `go` directive), Python 3 (stdlib only),
and network access to the Go module proxy on first build
(`GOPROXY=https://goproxy.cn,direct` is used automatically if `GOPROXY` is
unset in `run_demo.sh`).

```bash
# from the repository root
bash examples/shutdown-reliability/run_demo.sh          # both scenarios
bash examples/shutdown-reliability/run_demo.sh eof      # normal EOF only
bash examples/shutdown-reliability/run_demo.sh signal   # Ctrl-C during traffic only
```

Or use an already-built binary:

```bash
BGPIPE_BIN=/path/to/bgpipe bash examples/shutdown-reliability/run_demo.sh
```

Works on Linux, macOS and Windows (Git Bash): the signal scenario sends
`SIGINT` on POSIX and `CTRL_BREAK` to a new process group on Windows (the Go
runtime maps both to `SIGINT`).

### What the two scenarios do

- **`demo_eof.py`** generates deterministic JSON feeds and runs the real
  binary to completion:
  - 300 announces + 300 withdrawals with `--session 50` → the output contains
    exactly seq `1..50` (accepted announces) plus seq `301..600` (all
    withdrawals);
  - a 7-message `--origin 2 --block 2` quota cycle where seq 3 is dropped and
    the re-announced seq 6 is accepted after seq 4/5 withdraw the quota-holding
    prefixes → output seq set `{1,2,4,5,6,7}`;
  - the same cycle written to `quota.out.json.gz` is a complete gzip stream.
- **`demo_signal.py`** serves a slow NDJSON/HTTP feed (`slow` rate), starts
  `bgpipe --http 127.0.0.1:<port> --http-open read http://... -- limit ...
  -- write out.json`, polls `/ready`, lets messages flow, then sends the stop
  signal mid-stream. It asserts: exit code **0**, at least one `/ready`
  response with `stopping:true`, no `*.tmp` leftovers, and an output file that
  is a valid ordered contiguous prefix of the feed (the drained allowed set).

Artifacts and logs are written under `examples/shutdown-reliability/work/`
(created on demand; not committed).

## Automated tests

The same invariants are covered by fast in-process Go tests (no external
services, run on every platform):

```bash
go test ./stages/ -run 'TestShutdown' -v
go test ./core/   -run 'TestReadyReflectsStopping' -v
# real OS SIGINT wiring (Unix, non-race build):
go test ./core/ -run 'TestSignalTriggersCoordinatedStop' -v
```

`stages/shutdown_test.go` adds a test-only `slowfeed` producer and a
`recorder` oracle stage between `limit` and `write`, and covers:

- `TestShutdown_NormalEOF_QuotaRecovery` — EOF + withdrawal quota reset;
- `TestShutdown_NormalEOF_SessionVolume` — 300/300 volume with a binding
  session cap and exact set equality;
- `TestShutdown_StopDuringTraffic` — stop requested while a fast feed is
  arriving concurrently, across JSON and gzip outputs and with `--http`,
  repeated iterations; asserts recorder set == file set, contiguous prefix,
  no temp files, and `limit` session size == accepted count.

The shell integration suite also gained
`test/integration/21-shutdown-durability.sh`, which drives these same Python
demos against the integration-built binary (including the real signal path on
Linux CI).

## Manual reproduction by hand

```bash
# 1) finite file: normal EOF
go build -o /tmp/bgpipe .
python examples/shutdown-reliability/demo_eof.py --bgpipe /tmp/bgpipe

# 2) slow HTTP stream + Ctrl-C (terminal A)
python examples/shutdown-reliability/demo_signal.py --bgpipe /tmp/bgpipe
#    or do it manually:
python - <<'PY'
# start any slow JSON HTTP feed, e.g. the server embedded in demo_signal.py
PY
/tmp/bgpipe --http 127.0.0.1:18080 --http-open \
  -- read http://127.0.0.1:18081/stream \
  -- limit --session 100000 \
  -- write /tmp/out.json
# press Ctrl-C in the terminal running bgpipe; then:
#   curl -s http://127.0.0.1:18080/ready   # during shutdown: 503 stopping=true
#   wc -l /tmp/out.json; ls /tmp/*.tmp     # complete file, no leftovers
```
