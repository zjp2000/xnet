#!/usr/bin/env bash
# Modified for XNet.
set -e
cd "$(dirname "$0")"

"${GO:-go}" build -o bin/xnet "$@" ./cmd/xnet
"${GO:-go}" build -o bin/xnetd "$@" ./cmd/xnetd
