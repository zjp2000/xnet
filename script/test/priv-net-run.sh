#!/usr/bin/env bash
# Adapted from Glue for XNet (see docs/development.md).
set -e
if [[ ${DEBUG:-0} == 1 ]]; then set -x; fi

# Run a command in a private network namespace configured by CNI.
if (( $# == 0 )); then
    echo "Usage: $0 COMMAND [ARG...]" >&2
    exit 1
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
contid=$(printf '%x%x%x%x' "$RANDOM" "$RANDOM" "$RANDOM" "$RANDOM")
netnspath="/var/run/netns/$contid"

cleanup() {
    "$script_dir/exec-plugins.sh" del "$contid" "$netnspath" || true
    ip netns delete "$contid"
}

ip netns add "$contid"
trap cleanup EXIT
"$script_dir/exec-plugins.sh" add "$contid" "$netnspath"
ip netns exec "$contid" "$@"
