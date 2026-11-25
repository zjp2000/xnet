#!/usr/bin/env bash
# Adapted from Glue for XNet (see docs/development.md).
set -e

# Example: ./docker-run.sh busybox ip addr
if (( $# == 0 )); then
    echo "Usage: $0 [DOCKER-RUN-OPTIONS] IMAGE [COMMAND...]" >&2
    exit 1
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
contid=$(docker run -d --network none registry.k8s.io/pause:3.4.1)

cleanup() {
    if [[ -n ${netnspath:-} ]]; then
        "$script_dir/exec-plugins.sh" del "$contid" "$netnspath" || true
    fi
    docker rm -f "$contid" >/dev/null
}

trap cleanup EXIT
pid=$(docker inspect -f '{{ .State.Pid }}' "$contid")
netnspath="/proc/$pid/ns/net"

"$script_dir/exec-plugins.sh" add "$contid" "$netnspath"
docker run --rm --network "container:$contid" "$@"
