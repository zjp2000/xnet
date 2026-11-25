#!/usr/bin/env bash
# Modified for XNet; see NOTICE.
set -e
cd "$(dirname "$0")"

"${GO:-go}" build -o bin/xnet "$@" ./cmd/xnet
"${GO:-go}" build -o bin/xnetd "$@" ./cmd/xnetd
