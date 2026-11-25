#!/usr/bin/env bash
# Adapted from Glue for XNet (see docs/development.md).
set -e
if [[ ${DEBUG:-0} == 1 ]]; then set -x; fi

if [[ $# != 3 || ( $1 != add && $1 != del ) ]]; then
    echo "Usage: $0 add|del CONTAINER-ID NETNS-PATH" >&2
    exit 1
fi

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
export CNI_PATH="${CNI_PATH:-$script_dir/../../bin:/opt/cni/bin}"
export CNI_COMMAND="${1^^}"
export CNI_CONTAINERID="$2"
export CNI_NETNS="$3"

if [[ -n ${NETCONFPATH:-} ]]; then
    shopt -s nullglob
    configs=("$NETCONFPATH"/*.conf)
    if (( ${#configs[@]} == 0 )); then
        echo "No .conf files in $NETCONFPATH" >&2
        exit 1
    fi
else
    # Resolve the bundled subnetFile relative to this script, not the caller.
    cd -- "$script_dir"
    configs=(basic-test.conf)
fi

for i in "${!configs[@]}"; do
    netconf=${configs[i]}
    plugin=$(jq -er '.type' < "$netconf")
    if [[ ! $plugin =~ ^[[:alnum:]_-][[:alnum:]_.-]*$ ]]; then
        echo "$netconf: invalid plugin type: $plugin" >&2
        exit 1
    fi
    if ! binary=$(PATH="$CNI_PATH" type -P -- "$plugin"); then
        echo "$netconf: plugin $plugin not found in CNI_PATH" >&2
        exit 1
    fi
    export CNI_IFNAME="eth$i"

    if result=$("$binary" < "$netconf"); then
        printf '%s\n' "$result"
    else
        printf '%s: %s failed: %s\n' "$netconf" "$CNI_COMMAND" "$result" >&2
        exit 1
    fi
done
