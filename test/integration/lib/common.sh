#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C CNI_PATH=${CNI_PATH:-/opt/cni/bin}
unset XNET_FILES_TO_COPY_ON_BOOT
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)
bin_dir=${XNET_BIN_DIR:-$repo/bin}

fail() { printf '%s: %s\n' "$suite" "$*" >&2; exit 1; }
require_command() { command -v "$1" >/dev/null || fail "缺少命令 $1"; }

init_test() {
    suite=$1
    shift
    (( EUID == 0 )) || fail '需要 root；请在 Linux 测试 VM 运行'
    local tool
    for tool in ip iptables jq timeout "$@"; do require_command "$tool"; done
    [[ -x $bin_dir/xnet && -x $bin_dir/xnetd ]] || fail '请先运行 make build'
    work=$(mktemp -d -t xnet.XXXXXXXX)
    name=${work##*/}
    name=${name,,} # also used as a Kubernetes Pod name
    namespaces=()
    pids=()
    export XTABLES_LOCKFILE="$work/xtables.lock"
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM HUP
}

wait_until() {
    local seconds=$1 what=$2 deadline
    shift 2
    deadline=$((SECONDS + seconds))
    while ! "$@" >"$work/wait.log" 2>&1; do
        if (( SECONDS >= deadline )); then
            tail -n 10 "$work/wait.log" >&2
            fail "等待 $what 超时（${seconds}s，诊断将包含测试日志）：$*"
        fi
        sleep 0.1
    done
}

new_ns() {
    ip netns add "$1"
    namespaces+=("$1")
    ip -n "$1" link set lo up
}

register_pid() { pids+=("$1"); }

forget_pid() {
    local i
    for i in "${!pids[@]}"; do
        if [[ ${pids[i]} == "$1" ]]; then unset 'pids[i]'; fi
    done
}

# The process is a direct child; poll only until Bash can reap it without blocking.
stop_process() {
    local pid=$1 signal=${2:-TERM} expected=${3:-0} rc=0 deadline=$((SECONDS + 10))
    if kill -0 "$pid" 2>/dev/null; then kill -s "$signal" "$pid" || return; fi
    while kill -0 "$pid" 2>/dev/null; do
        if (( SECONDS >= deadline )); then
            kill -KILL "$pid" 2>/dev/null || true
            deadline=$((SECONDS + 2))
            while kill -0 "$pid" 2>/dev/null && (( SECONDS < deadline )); do sleep 0.05; done
            if ! kill -0 "$pid" 2>/dev/null; then
                wait "$pid" 2>/dev/null || true
                forget_pid "$pid"
            fi
            printf 'PID %s 未按时停止，已尝试强制终止\n' "$pid" >&2
            return 1
        fi
        sleep 0.05
    done
    wait "$pid" 2>/dev/null || rc=$?
    forget_pid "$pid"
    [[ $expected == any || $rc == "$expected" ]] || { echo "PID $pid 退出码 $rc，预期 $expected" >&2; return 1; }
}

collect_diagnostics() {
    local dest ns cmd
    dest=$repo/artifacts/integration/$(date -u +%Y%m%dT%H%M%S)-$name/$suite
    mkdir -p -- "$dest" || return
    for cmd in "$work"/*.log "$work"/*.json; do
        [[ ! -f $cmd ]] || cp -- "$cmd" "$dest/"
    done
    for ns in "${namespaces[@]}"; do
        mkdir -p -- "$dest/$ns"
        for cmd in link addr route neigh; do
            ip -n "$ns" -d "$cmd" show >"$dest/$ns/ip-$cmd.txt" 2>&1
        done
        timeout 3 ip netns exec "$ns" iptables-save >"$dest/$ns/iptables.txt" 2>&1
        timeout 3 ip netns exec "$ns" nft list ruleset >"$dest/$ns/nftables.txt" 2>&1
    done
    ls -l -- "/var/lib/cni/networks/$name" "$work/cache" "$work/"*.policy >"$dest/ipam-cache-endpoints.txt" 2>&1
    printf '诊断目录：%s\n' "$dest" >&2
}

cleanup() {
    local rc=$? pid ns failed=0 remaining
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    if (( rc != 0 )); then collect_diagnostics; fi
    for pid in "${pids[@]}"; do stop_process "$pid" TERM any || failed=1; done
    for ns in "${namespaces[@]}"; do
        # Interrupted concurrent CNI calls may have children that outlive their shell.
        if ! remaining=$(ip netns pids "$ns"); then
            failed=1
        elif [[ -n $remaining ]]; then
            printf '测试 netns %s 仍有 PID：%s；尝试终止\n' "$ns" "$remaining" >&2
            while read -r pid; do kill -KILL "$pid" 2>/dev/null || true; done <<<"$remaining"
            failed=1
        fi
        if ! ip netns del "$ns"; then
            printf '未能清理测试 netns：%s\n' "$ns" >&2
            failed=1
        fi
    done
    if (( failed == 0 )); then
        rm -rf -- "/var/lib/cni/networks/$name" "$work" || failed=1
    fi
    if (( failed != 0 )); then
        printf '清理失败；请检查 %s、/var/lib/cni/networks/%s 和对应 netns\n' "$work" "$name" >&2
        if (( rc == 0 )); then rc=1; fi
    fi
    exit "$rc"
}
