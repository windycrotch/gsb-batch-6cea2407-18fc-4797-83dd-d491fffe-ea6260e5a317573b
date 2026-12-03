#!/usr/bin/env bash
# 21-shutdown-durability.sh
#
# Verifies the read -> limit -> write shutdown contract end-to-end through the
# real binary, using the reproducible Python harness shipped under
# examples/shutdown-reliability/:
#   * normal EOF: published set == limit allowed set, quota release after
#     withdrawals, complete gzip output, no *.tmp leftovers;
#   * stop signal while messages arrive over a slow HTTP feed: clean exit 0,
#     /ready reports stopping=true during finalization, output is a complete
#     contiguous prefix and no half-files remain.
#
# No docker needed; python3 with stdlib only.
. "$(dirname "$0")/lib.sh"

SAMPLE="$DIR/../../examples/shutdown-reliability"

# pick a working Python 3 (on Windows "python3" may be the inert Store alias)
PY=""
for c in python3 python py; do
	if "$c" -c 'import sys; assert sys.version_info[0] >= 3' 2>/dev/null; then
		PY="$c"
		break
	fi
done
[ -n "$PY" ] || fail "a working python3/python is required"

msg "shutdown durability: EOF scenarios"
"$PY" -I "$SAMPLE/demo_eof.py" --bgpipe "$BGPIPE" --work "$WORK/eof" ||
	fail "EOF shutdown consistency demo failed (see $WORK/eof)"

msg "shutdown durability: SIGINT during concurrent HTTP feed"
"$PY" -I "$SAMPLE/demo_signal.py" --bgpipe "$BGPIPE" --work "$WORK/signal" --warmup 2 ||
	fail "signal shutdown demo failed (see $WORK/signal/bgpipe.stderr.log)"

msg "shutdown durability: all checks passed"
