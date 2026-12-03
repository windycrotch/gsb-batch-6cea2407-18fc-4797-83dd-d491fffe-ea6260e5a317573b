#!/usr/bin/env python3
"""
demo_eof.py — reproducible "normal end of input" shutdown sample for bgpipe.

Runs the REAL bgpipe binary on a generated JSON feed through
`read -> limit -> recorder-equivalent expectations -> write` and verifies the
durability contract:

  * the process exits 0 after the reader reaches EOF;
  * the published file contains exactly the messages limit allowed
    (computed independently here);
  * no *.tmp / half-file is left next to the target;
  * the quota-recovery scenario proves withdrawn prefixes release their
    session/origin/block quota so a re-announcement is accepted again;
  * a gzip target is a complete, readable stream.

Only Python stdlib is used. The bgpipe binary is taken from $BGPIPE_BIN or
--bgpipe; otherwise `go build` is invoked from the repository root.
"""
import argparse
import gzip
import json
import os
import subprocess
import sys
import tempfile
from pathlib import Path


def json_line(seq, prefix, origin=None, withdraw=False):
    if withdraw:
        data = {"unreach": [prefix]}
    else:
        data = {
            "reach": [prefix],
            "attrs": {
                "ORIGIN": {"flags": "T", "value": "IGP"},
                "ASPATH": {"flags": "T", "value": [65000, origin]},
                "NEXTHOP": {"flags": "T", "value": "192.0.2.1"},
            },
        }
    return json.dumps(
        ["R", seq, "2026-12-03T00:00:00.000", "UPDATE", data, None],
        separators=(",", ":"),
    ) + "\n"


def write_feed(path: Path, rows):
    path.write_text("".join(
        json_line(seq, p, origin, wd) for seq, p, origin, wd in rows
    ), encoding="utf-8", newline="\n")


def read_seqs(path: Path):
    op = gzip.open if str(path).endswith(".gz") else open
    seqs, bad = [], 0
    with op(path, "rt", encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            try:
                arr = json.loads(line)
                seqs.append(int(arr[1]))
            except Exception:
                bad += 1
    return seqs, bad


def no_temp_files(d: Path):
    return [p.name for p in d.iterdir() if ".tmp" in p.name]


def run_bgpipe(bgpipe: str, work: Path, args, logname: str):
    log = work / logname
    with open(log, "wb") as lf:
        p = subprocess.run([bgpipe, "--log", "warn"] + args,
                           stdout=lf, stderr=subprocess.STDOUT, cwd=work)
    return p.returncode, log


def build_binary(repo_root: Path) -> str:
    ext = ".exe" if os.name == "nt" else ""
    out = repo_root / "examples" / "shutdown-reliability" / "work" / f"bgpipe{ext}"
    out.parent.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ)
    env.setdefault("GOPROXY", "https://goproxy.cn,direct")
    print(f"[eof] building {out} ...", flush=True)
    subprocess.run(["go", "build", "-o", str(out), "."], cwd=repo_root,
                   check=True, env=env)
    return str(out)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--bgpipe", default=os.environ.get("BGPIPE_BIN", ""))
    ap.add_argument("--work", default="")
    a = ap.parse_args()

    script_dir = Path(__file__).resolve().parent
    repo_root = script_dir.parent.parent
    work = Path(a.work) if a.work else script_dir / "work" / "eof"
    work.mkdir(parents=True, exist_ok=True)
    bgpipe = a.bgpipe or os.environ.get("BGPIPE_BIN") or build_binary(repo_root)
    assert Path(bgpipe).exists(), f"bgpipe binary not found: {bgpipe}"

    failures = []

    def check(name, cond, detail=""):
        print(f"[eof] {'PASS' if cond else 'FAIL'}: {name} {detail}", flush=True)
        if not cond:
            failures.append(name)

    # ---- Scenario 1: volume + binding --session cap -----------------------
    n, k = 300, 50
    rows = []
    for i in range(1, n + 1):
        p = f"10.{(i // 256) % 256}.{i % 256}.0/24"
        rows.append((i, p, 1000 + i % 50, False))
    for i in range(1, n + 1):
        p = f"10.{(i // 256) % 256}.{i % 256}.0/24"
        rows.append((n + i, p, 0, True))
    feed = work / "volume.json"
    out = work / "volume.out.json"
    write_feed(feed, rows)

    rc, log = run_bgpipe(bgpipe, work, [
        "--", "read", str(feed),
        "--", "limit", "--session", str(k),
        "--", "write", str(out),
    ], "volume.log")
    check("volume exit 0", rc == 0, f"rc={rc} log={log}")
    seqs, bad = read_seqs(out) if out.exists() else ([], -1)
    want = list(range(1, k + 1)) + list(range(n + 1, 2 * n + 1))
    check("volume set == limit allowed (50 announces + 300 withdrawals)",
          seqs == want and bad == 0, f"got {len(seqs)} lines, bad={bad}")
    check("volume no temp leftovers", no_temp_files(work) == [],
          str(no_temp_files(work)))

    # ---- Scenario 2: origin/block quota release after withdrawal ---------
    qrows = [
        (1, "10.0.0.0/24", 200, False),   # accepted (origin/block 1/2)
        (2, "10.0.1.0/24", 200, False),   # accepted (2/2)
        (3, "10.0.2.0/24", 200, False),   # dropped: quota full
        (4, "10.0.0.0/24", 0, True),      # withdraw p1 -> counters 1/2
        (5, "10.0.1.0/24", 0, True),     # withdraw p2 -> counters 0 evicted
        (6, "10.0.2.0/24", 200, False),   # re-announce p3 -> accepted again
        (7, "10.0.2.0/24", 0, True),      # withdraw p3 -> zero
    ]
    qfeed = work / "quota.json"
    qout = work / "quota.out.json"
    write_feed(qfeed, qrows)
    rc, log = run_bgpipe(bgpipe, work, [
        "--", "read", str(qfeed),
        "--", "limit", "--session", "1000", "--origin", "2", "--block", "2",
        "--", "write", str(qout),
    ], "quota.log")
    check("quota exit 0", rc == 0, f"rc={rc} log={log}")
    qseqs, qbad = read_seqs(qout) if qout.exists() else ([], -1)
    check("quota recovery publishes exactly {1,2,4,5,6,7}",
          qseqs == [1, 2, 4, 5, 6, 7] and qbad == 0, f"got {qseqs} bad={qbad}")

    # ---- Scenario 3: gzip target is a complete valid stream --------------
    gzout = work / "quota.out.json.gz"
    rc, log = run_bgpipe(bgpipe, work, [
        "--", "read", str(qfeed),
        "--", "limit", "--origin", "2", "--block", "2",
        "--", "write", str(gzout),
    ], "gzip.log")
    gz_ok = False
    gz_n = 0
    if rc == 0 and gzout.exists():
        try:
            gz_n, gz_bad = read_seqs(gzout)
            gz_ok = gz_bad == 0 and gz_n == [1, 2, 4, 5, 6, 7]
        except Exception as e:
            print(f"[eof] gzip read error: {e}", flush=True)
    check("gzip output complete and matching", gz_ok, f"rc={rc}")
    check("gzip no temp leftovers", no_temp_files(work) == [],
          str(no_temp_files(work)))

    print(f"[eof] artifacts in {work}", flush=True)
    if failures:
        print(f"[eof] FAILURES: {failures}", file=sys.stderr)
        return 1
    print("[eof] ALL EOF SCENARIOS PASSED", flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
