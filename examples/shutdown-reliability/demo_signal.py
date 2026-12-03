#!/usr/bin/env python3
"""
demo_signal.py — reproducible "stop signal while messages arrive" sample.

It starts a slow HTTP JSON feed, launches the real bgpipe with --http against
it (read http://... -> limit -> write out.json), polls /ready throughout, then
delivers a stop signal exactly like an operator pressing Ctrl-C:

  * POSIX: SIGINT to the bgpipe process;
  * Windows: CTRL_BREAK to the new process group (Go maps it to SIGINT;
    CTRL_C cannot be targeted at a child group).

The demo then verifies the shutdown contract:
  * bgpipe exits cleanly (rc=0) after the coordinated drain;
  * the /ready probe reported "stopping": true (HTTP 503) during finalization;
  * the published file is a complete, valid JSON stream containing an ordered,
    contiguous prefix of the feed (the set limit allowed == the set written);
  * no *.tmp / half-file remains.

Only Python stdlib is used.
"""
import argparse
import json
import os
import signal
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path


def pick_port() -> int:
    import socket
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def make_feed_server(port: int, rate: float):
    state = {"seq": 0}
    lock = threading.Lock()

    class FeedHandler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def do_GET(self):
            self.send_response(200)
            self.send_header("Content-Type", "application/x-ndjson")
            self.send_header("Transfer-Encoding", "chunked")
            self.end_headers()
            while True:
                with lock:
                    state["seq"] += 1
                    seq = state["seq"]
                a = (seq // 256) % 256
                b = seq % 256
                origin = 1000 + seq % 50
                line = json.dumps([
                    "R", seq, "2026-12-03T00:00:00.000", "UPDATE",
                    {"reach": [f"10.{a}.{b}.0/24"],
                     "attrs": {"ASPATH": {"flags": "T", "value": [65000, origin]}}},
                    None,
                ], separators=(",", ":")) + "\n"
                try:
                    self.wfile.write(line.encode())
                    self.wfile.flush()
                except OSError:
                    return  # bgpipe closed the connection during shutdown
                time.sleep(1.0 / rate)

    srv = ThreadingHTTPServer(("127.0.0.1", port), FeedHandler)
    th = threading.Thread(target=srv.serve_forever, daemon=True)
    th.start()
    return srv


class ReadyWatcher(threading.Thread):
    """Tight /ready sampler that records the stopping flag.

    Polls in a spin loop (no sleep between successful requests) so even a
    very short finalization window (the flag is set at the start of
    RequestStop and stays true until HTTP shutdown at exit) is sampled
    reliably on a loaded host.
    """

    def __init__(self, port: int):
        super().__init__(daemon=True)
        self.port = port
        self.stop_evt = threading.Event()
        self.saw_stopping = False
        self.stopping_hits = 0
        self.codes = []
        self.bodies = 0

    def run(self):
        url = f"http://127.0.0.1:{self.port}/ready"
        while not self.stop_evt.is_set():
            try:
                with urllib.request.urlopen(url, timeout=0.3) as resp:
                    code = resp.status
                    body = resp.read().decode("utf-8", "replace")
            except urllib.error.HTTPError as e:
                code = e.code
                body = e.read().decode("utf-8", "replace")
            except OSError:
                time.sleep(0.002)
                continue
            self.codes.append(code)
            self.bodies += 1
            try:
                if json.loads(body).get("stopping") is True:
                    self.saw_stopping = True
                    self.stopping_hits += 1
            except Exception:
                pass

    def stop(self):
        self.stop_evt.set()


def read_seqs(path: Path):
    seqs, bad = [], 0
    with open(path, "r", encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            try:
                seqs.append(int(json.loads(line)[1]))
            except Exception:
                bad += 1
    return seqs, bad


def send_stop(p):
    if os.name == "nt":
        import ctypes
        k = ctypes.windll.kernel32
        # CTRL_BREAK_EVENT=1; the child was created with CREATE_NEW_PROCESS_GROUP
        ok = k.GenerateConsoleCtrlEvent(signal.CTRL_BREAK_EVENT, p.pid)
        print(f"[signal] GenerateConsoleCtrlEvent(CTRL_BREAK, {p.pid}) -> {ok}", flush=True)
    else:
        os.kill(p.pid, signal.SIGINT)
        print(f"[signal] sent SIGINT to pid {p.pid}", flush=True)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bgpipe", default=os.environ.get("BGPIPE_BIN", ""))
    ap.add_argument("--work", default="")
    ap.add_argument("--warmup", type=float, default=2.5)
    ap.add_argument("--rate", type=float, default=200)
    ap.add_argument("--suffix", default=".json", choices=[".json", ".json.gz"])
    a = ap.parse_args()

    script_dir = Path(__file__).resolve().parent
    repo_root = script_dir.parent.parent
    work = Path(a.work) if a.work else script_dir / "work" / "signal"
    work.mkdir(parents=True, exist_ok=True)
    bgpipe = a.bgpipe or os.environ.get("BGPIPE_BIN")
    if not bgpipe:
        ext = ".exe" if os.name == "nt" else ""
        bgpipe = str(script_dir / "work" / f"bgpipe{ext}")
    assert Path(bgpipe).exists(), f"bgpipe binary not found: {bgpipe} (run run_demo.sh first)"

    feed_port = pick_port()
    http_port = pick_port()
    srv = make_feed_server(feed_port, a.rate)
    print(f"[signal] feed on http://127.0.0.1:{feed_port}/stream", flush=True)
    print(f"[signal] http API on http://127.0.0.1:{http_port}/ready", flush=True)

    out = work / ("out" + a.suffix)
    stderr_log = open(work / "bgpipe.stderr.log", "wb")
    creation = subprocess.CREATE_NEW_PROCESS_GROUP if os.name == "nt" else 0
    cmd = [
        bgpipe, "--log", "info",
        "--http", f"127.0.0.1:{http_port}", "--http-open",
        "--", "read", f"http://127.0.0.1:{feed_port}/stream",
        "--", "limit", "--session", "100000", "--origin", "100000", "--block", "100000",
        "--", "write", str(out),
    ]
    if a.suffix == ".json.gz":
        cmd += ["--compress", "gz"]
    p = subprocess.Popen(cmd, stdout=stderr_log, stderr=subprocess.STDOUT,
                           cwd=work, creationflags=creation)
    print(f"[signal] bgpipe pid={p.pid}", flush=True)

    watcher = ReadyWatcher(http_port)
    watcher.start()

    failures = []
    rc = -1
    try:
        # wait for the HTTP API to come up (/hc returns 200)
        up = False
        deadline = time.time() + 15
        while time.time() < deadline:
            try:
                with urllib.request.urlopen(f"http://127.0.0.1:{http_port}/hc", timeout=1) as r:
                    if r.status == 200:
                        up = True
                        break
            except OSError:
                time.sleep(0.05)
        print(f"[signal] http API up={up}", flush=True)
        if not up:
            failures.append("http API did not come up")

        # let messages flow concurrently with the future stop
        time.sleep(a.warmup)

        t0 = time.time()
        send_stop(p)
        try:
            rc = p.wait(timeout=25)
        except subprocess.TimeoutExpired:
            print("[signal] TIMEOUT waiting for exit; killing", flush=True)
            p.kill()
            rc = -9
        dt = time.time() - t0
        print(f"[signal] bgpipe exited rc={rc} after {dt:.2f}s; "
              f"ready watcher stopping_hits={watcher.stopping_hits}", flush=True)
        # let the watcher drain a final sample
        time.sleep(0.05)
    finally:
        watcher.stop()
        watcher.join(timeout=3)
        stderr_log.close()
        srv.shutdown()

    def check(name, cond, detail=""):
        print(f"[signal] {'PASS' if cond else 'FAIL'}: {name} {detail}", flush=True)
        if not cond:
            failures.append(name)

    check("bgpipe exits 0 after stop signal", rc == 0, f"rc={rc}")
    check("/ready reported stopping=true during finalization", watcher.saw_stopping,
          f"responses={watcher.bodies} stopping_hits={watcher.stopping_hits} "
          f"codes_tail={watcher.codes[-5:]}")

    time.sleep(0.3)
    tmp = [x.name for x in work.iterdir() if ".tmp" in x.name]
    check("no *.tmp leftovers", tmp == [], str(tmp))

    if a.suffix == ".json.gz":
        import gzip
        try:
            with gzip.open(out, "rt", encoding="utf-8") as f:
                seqs, bad = [], 0
                for line in f:
                    line = line.strip()
                    if line:
                        try:
                            seqs.append(int(json.loads(line)[1]))
                        except Exception:
                            bad += 1
        except Exception as e:
            seqs, bad = [], -1
            print(f"[signal] gzip read error: {e}", flush=True)
    else:
        seqs, bad = read_seqs(out) if out.exists() else ([], -1)

    check("output file exists and is valid", out.exists() and bad == 0,
          f"exists={out.exists()} bad={bad}")
    contiguous = all(s == i + 1 for i, s in enumerate(seqs))
    check("published set is an ordered contiguous feed prefix",
          contiguous and len(seqs) >= 50, f"lines={len(seqs)} contiguous={contiguous}")

    print(f"[signal] output: {out} ({len(seqs)} messages)", flush=True)
    print(f"[signal] bgpipe log: {work / 'bgpipe.stderr.log'}", flush=True)

    if failures:
        print(f"[signal] FAILURES: {failures}", file=sys.stderr)
        return 1
    print("[signal] SIGNAL SCENARIO PASSED", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
