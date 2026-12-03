#!/usr/bin/env bash
# Reproducible local sample for the bgpipe shutdown/durability fix.
#
#   ./run_demo.sh           # build bgpipe and run both scenarios
#   ./run_demo.sh eof       # only the normal end-of-input consistency demo
#   ./run_demo.sh signal    # only the SIGINT-during-traffic demo
#
# Override the binary with BGPIPE_BIN=/path/to/bgpipe.
# Requires Go (to build) and Python 3 (stdlib only).
set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$DIR/../.." && pwd)"
WORK="$DIR/work"
mkdir -p "$WORK"

PY="${PYTHON:-}"
if [ -z "$PY" ]; then
	# NB: on Windows the "python3" name can be the inert Microsoft Store
	# App Execution Alias (exits ~49 with no output), so probe each candidate
	# by actually running a tiny Python 3 snippet.
	for c in python3 python py; do
		if "$c" -c 'import sys; assert sys.version_info[0] >= 3; sys.stdout.write("py3-ok")' 2>/dev/null | grep -q py3-ok; then
			PY="$c"
			break
		fi
	done
fi
if [ -z "$PY" ]; then
	echo "a working Python 3 interpreter (python3/python) is required" >&2
	exit 1
fi
echo "==> using Python: $PY"

EXT=""
case "$(uname -s 2>/dev/null || echo unknown)" in
	MINGW*|MSYS*|CYGWIN*|Windows*) EXT=".exe" ;;
esac

if [ -z "${BGPIPE_BIN:-}" ]; then
	BGPIPE_BIN="$WORK/bgpipe$EXT"
	if [ ! -x "$BGPIPE_BIN" ]; then
		echo "==> building bgpipe -> $BGPIPE_BIN"
		(
			cd "$ROOT"
			export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
			go build -o "$BGPIPE_BIN" .
		)
	fi
fi
export BGPIPE_BIN
echo "==> using BGPIPE_BIN=$BGPIPE_BIN"
"$BGPIPE_BIN" --version 2>/dev/null | head -1 || true

what="${1:-all}"
case "$what" in
	eof)
		"$PY" -I "$DIR/demo_eof.py"
		;;
	signal)
		"$PY" -I "$DIR/demo_signal.py"
		;;
	all)
		"$PY" -I "$DIR/demo_eof.py"
		"$PY" -I "$DIR/demo_signal.py"
		;;
	*)
		echo "unknown scenario: $what (want: eof|signal|all)" >&2
		exit 2
		;;
esac

echo "==> demo complete; artifacts under $WORK"
