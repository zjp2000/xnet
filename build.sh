#!/usr/bin/env bash
# Adapted from Glue for XNet (see README.md).
set -e
cd "$(dirname "$0")"

"${GO:-go}" build -o bin/xnet "$@" ./cni-plugins/xnet
"${GO:-go}" build -o bin/xnetd "$@" ./xnetd
