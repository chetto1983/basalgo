#!/usr/bin/env bash
# No Go file over 600 lines, tests included.
set -euo pipefail
over=$(git ls-files -z '*.go' | xargs -0 wc -l | awk '$2 != "total" && $1 > 600')
[ -z "$over" ] || { echo "over 600 lines:"; echo "$over"; exit 1; }
