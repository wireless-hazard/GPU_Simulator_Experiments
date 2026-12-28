#!/usr/bin/env bash
# Module 1, example 04: record the launch path with MGPUSim's own tracer and
# read it back with SQL (and, optionally, Daisen). This is an independent
# check of example 02: same empty kernel, same default AQL queue, different tool.
#
#   examples/04_launch_timeline/sim/run.sh            # 3 launches
#   examples/04_launch_timeline/sim/run.sh 5 --daisen # 5 launches, then open Daisen
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../../../../.." && pwd)
launches=${1:-3}
out="$here/out"
mkdir -p "$out"
rm -f "$out/timeline.sqlite3"

# -trace-vis records every message and task; the metrics and the trace go to
# the same file (-trace-vis-db-file is ignored in MGPUSim v5).
(cd "$repo/mgpusim" && go run ./amd/samples/empty_kernel -timing -trace-vis -disable-rtm \
    -launch-count "$launches" -num-blocks 4 -block-size 256 \
    -metric-file-name="$out/timeline")

sqlite3 -readonly -header -column "$out/timeline.sqlite3" < "$here/timeline.sql"

echo
echo "Kernel time recorded by the simulator:"
sqlite3 -readonly -header -column "$out/timeline.sqlite3" \
    "SELECT Location, round(Value*1e9, 1) AS ns FROM mgpusim_metrics WHERE What='kernel_time';"

if [[ "${2:-}" == "--daisen" ]]; then
    daisen=$(command -v daisen || echo "$HOME/go/bin/daisen")
    echo "Opening Daisen on http://localhost:3001 (Ctrl-C to stop)"
    exec "$daisen" -sqlite "$out/timeline.sqlite3" -open
fi
