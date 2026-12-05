#!/usr/bin/env bash
# Usage: ./bench.sh <binary> [header] [group] [unix-timestamp]
# Runs one direct search with test.conf (NZB is only saved to test-nzb/) and times it.
set -euo pipefail
cd "$(dirname "$0")"
BIN=${1:?binary, e.g. ./nzb-monkey-go-orig}
HEADER=${2:-EXAMPLE-HEADER}
GROUP=${3:-alt.binaries.busy}
DATE=${4:-0}
LOG=bench-$(basename "$BIN")-$(date +%H%M%S).log
echo "$BIN: '$HEADER' in $GROUP around $(date -d @$DATE)" | tee "$LOG"
/usr/bin/time -f "TOTAL %e s, max RSS %M KB" "$BIN" --config test.conf --debug -s "$HEADER" -g "$GROUP" -d "$DATE" -t bench 2>&1 | tee -a "$LOG" | grep -v "^\s*$" | tail -25
echo "log: $LOG"
