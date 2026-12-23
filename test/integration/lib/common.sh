#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C CNI_PATH=${CNI_PATH:-/opt/cni/bin}
export XNET_INSTALL_CNI=false
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd -P)
bin_dir=${XNET_BIN_DIR:-$repo/bin}

fail() { printf '%s: %s\n' "$suite" "$*" >&2; exit 1; }
require_command() { command -v "$1" >/dev/null || fail "缺少命令 $1"; }

init_test() {
    suite=$1
    shift
    (( EUID == 0 )) || fail '需要 root；请在 Linux 测试 VM 运行'
    local tool
    for tool in ip nft jq timeout "$@"; do require_command "$tool"; done
    [[ -x $bin_dir/xnet && -x $bin_dir/xnetd ]] || fail '请先运行 make build'
    work=$(mktemp -d -t xnet.XXXXXXXX)
    name=${work##*/}
    name=${name,,} # also used as a Kubernetes Pod name
    namespaces=()
    pids=()
    trap cleanup EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    trap 'exit 129' HUP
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

assert_no_table() {
    local ns=$1 family=$2 table=$3
    ip netns exec "$ns" nft -j list tables |
        jq -e --arg family "$family" --arg table "$table" '
            all(.nftables[].table?; .family != $family or .name != $table)' >/dev/null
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
    local owner=$1 parent=$repo/artifacts/integration run dest ns cmd
    local -a as_user=()
    # Create shared parents as the invoking user, not as root.
    if [[ -n $owner ]]; then as_user=(sudo -u "#${owner%:*}" -g "#${owner#*:}" --); fi
    if [[ -L $repo/artifacts || -L $parent ]] || ! "${as_user[@]}" mkdir -p -- "$parent" ||
        ! cd -P -- "$parent" || [[ $PWD != "$parent" ]]; then
        printf '无法创建诊断目录，请检查 artifacts/integration 的权限及符号链接\n' >&2
        return 1
    fi
    run=$(date -u +%Y%m%dT%H%M%S)-$name
    mkdir -m 700 -- "$run" && cd -P -- "./$run" || return 1
    [[ $PWD == "$parent/$run" && -O . ]] || return 1
    printf '%s\n' "$PWD"
    dest=$suite
    mkdir -- "$dest" || return 1
    for cmd in "$work"/*.log "$work"/*.json; do
        [[ ! -f $cmd ]] || cp -- "$cmd" "$dest/"
    done
    for ns in "${namespaces[@]}"; do
        [[ -e /run/netns/$ns ]] || continue
        mkdir -p -- "$dest/$ns" || continue
        for cmd in link addr route neigh; do
            ip -n "$ns" -d "$cmd" show >"$dest/$ns/ip-$cmd.txt" 2>&1
        done
        timeout 3 ip netns exec "$ns" nft -a list ruleset >"$dest/$ns/nftables.txt" 2>&1
    done
    ls -l -- "/var/lib/cni/networks/$name" "$work/cache" "$work/"*.policy >"$dest/ipam-cache-endpoints.txt" 2>&1
}

cleanup() {
    local rc=$? pid ns remaining run='' owner='' dest
    local -a errors=()
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    if [[ ${SUDO_UID:-} =~ ^[1-9][0-9]*$ && ${SUDO_GID:-} =~ ^[0-9]+$ ]]; then owner=$SUDO_UID:$SUDO_GID; fi
    if (( rc != 0 )); then run=$(collect_diagnostics "$owner"); fi
    for pid in "${pids[@]}"; do
        stop_process "$pid" TERM any || errors+=("未能停止测试 PID：$pid")
    done
    for ns in "${namespaces[@]}"; do
        # Interrupted concurrent CNI calls may have children that outlive their shell.
        if ! remaining=$(ip netns pids "$ns"); then
            errors+=("无法查询测试 netns 中的 PID：$ns")
        elif [[ -n $remaining ]]; then
            printf '测试 netns %s 仍有 PID：%s；尝试终止\n' "$ns" "$remaining" >&2
            while read -r pid; do kill -KILL "$pid" 2>/dev/null || true; done <<<"$remaining"
            errors+=("测试 netns $ns 仍有 PID：$remaining（已尝试终止）")
        fi
        if ! ip netns del "$ns"; then errors+=("未能清理测试 netns：$ns"); fi
    done
    if (( ${#errors[@]} == 0 )) && ! remaining=$(rm -rf -- "/var/lib/cni/networks/$name" "$work" 2>&1); then
        errors+=("未能清理 IPAM 或临时目录：/var/lib/cni/networks/$name $work${remaining:+$'\n'$remaining}")
    fi
    if (( ${#errors[@]} != 0 )); then
        printf '清理失败：%s\n' "${errors[@]}" >&2
        printf '请检查 %s 和 /var/lib/cni/networks/%s\n' "$work" "$name" >&2
        if (( rc == 0 )); then
            run=$(collect_diagnostics "$owner")
            rc=1
        fi
    fi
    if [[ -n $run ]] && cd -P -- "$run" && [[ $PWD == "$run" && -O . ]]; then
        dest=$suite
        [[ -d $dest ]] || dest=.
        if (( ${#errors[@]} != 0 )); then
            printf '%s\n' "${errors[@]}" "请检查 $work 和 /var/lib/cni/networks/$name" >"$dest/cleanup.log"
        fi
        if [[ -n $owner ]]; then
            chown -hR -P -- "$owner" . || printf '无法移交本次诊断产物的所有权\n' >&2
        fi
        printf '诊断目录：%s\n' "$run/$dest" >&2
    fi
    exit "$rc"
}
