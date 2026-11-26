#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
unset XNET_FILES_TO_COPY_ON_BOOT

fail() { printf 'xnetd 测试失败：%s\n' "$*" >&2; exit 1; }

(( EUID == 0 )) || fail '需要 root，请在 Linux 测试虚拟机运行 make test-xnetd'
for tool in ip iptables tc jq; do
    command -v "$tool" >/dev/null || fail "缺少命令 $tool"
done
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
agent=$repo/bin/xnetd
[[ -x $agent ]] || fail '找不到 bin/xnetd，请先运行 make build'

work=$(mktemp -d -t xnetd-test.XXXXXX)
ns=${work##*/}
subnet=$work/subnet.json
log=$work/agent.log
export XTABLES_LOCKFILE="$work/xtables.lock"
pid=
created=0
cleanup() {
    local rc=$?
    if [[ -n $pid ]]; then
        # 正常退出超时或测试中断时，强制终止，随命名空间一起清理数据面。
        kill -KILL "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    fi
    if (( created )) && ! ip netns del "$ns"; then rc=1; fi
    if (( rc != 0 )) && [[ -s $log ]]; then tail -n 30 "$log" >&2; fi
    rm -rf -- "$work" || rc=1
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP

ns_exec() { ip netns exec "$ns" "$@"; }
ip netns add "$ns"
created=1
ip -n "$ns" link add lab-parent type veth peer name lab-peer
ip -n "$ns" link set lab-parent up
ip -n "$ns" link set lab-peer up
ns_exec iptables -t nat -N KUBE-MARK-MASQ

run_case() {
    local kind=$1 mode=$2 i rc=0 rules filters prefix=21
    if [[ $kind == ipvlan && $mode != l2 ]]; then prefix=24; fi
    printf '测试 %s %s\n' "$kind" "$mode"
    ip netns exec "$ns" "$agent" \
        -stick-cni-master=lab-parent -stick-cni-type="$kind" -stick-cni-mode="$mode" \
        -pod-cidr=172.24.0.0/21 -node-cidr=172.24.0.0/24 -service-cidr=172.23.0.0/24 \
        -subnet-file="$subnet" >"$log" 2>&1 &
    pid=$!
    for ((i=0; i<100; i++)); do
        kill -0 "$pid" 2>/dev/null || fail 'Agent 在发布子网前退出'
        [[ -s $subnet ]] && break
        sleep 0.1
    done
    [[ -s $subnet ]] || fail '等待 subnet.json 超时'
    jq -e --arg kind "$kind" --arg mode "$mode" '
        .podCIDR == "172.24.0.0/21" and .nodeCIDR == "172.24.0.0/24" and
        .serviceCIDR == "172.23.0.0/24" and
        .Master == {Type: $kind, Master: "lab-parent", Mode: $mode}
    ' "$subnet" >/dev/null || fail 'subnet.json 与启动参数不一致'
    ip -n "$ns" -j -d -4 addr show dev xnet | jq -e --arg kind "$kind" --arg mode "$mode" --argjson prefix "$prefix" '
        .[0] | .linkinfo.info_kind == $kind and .linkinfo.info_data.mode == $mode and
        any(.addr_info[]; .local == "172.24.0.1" and .prefixlen == $prefix)
    ' >/dev/null || fail 'xnet 的设备类型、模式或地址不符'
    if [[ $prefix == 21 ]]; then
        ns_exec iptables -t nat -C PREROUTING -j XNET-PREROUTING
        ns_exec iptables -t nat -C XNET-PREROUTING -s 172.24.0.0/24 -d 172.23.0.0/24 -i xnet -j KUBE-MARK-MASQ
    elif ns_exec iptables -t nat -S XNET-PREROUTING >/dev/null 2>&1; then
        fail 'L3/L3S 不应安装 L2 的 Service 接管规则'
    fi
    if [[ $kind/$mode == macvlan/bridge || $kind/$mode == ipvlan/l2 || $kind/$mode == ipvlan/l3s ]]; then
        ns_exec iptables -t nat -C POSTROUTING -j XNET-POSTROUTING
        ns_exec iptables -t nat -C XNET-POSTROUTING -s 172.24.0.0/24 -o lab-parent ! -d 172.24.0.0/21 \
            -m addrtype ! --src-type LOCAL -m conntrack ! --ctorigdst 172.23.0.0/24 -j MASQUERADE
    elif ns_exec iptables -t nat -S XNET-POSTROUTING >/dev/null 2>&1; then
        fail "$kind $mode 不应安装出口 SNAT 规则"
    fi
    if [[ $kind/$mode == ipvlan/l3s ]]; then
        ns_exec iptables -t nat -C XNET-POSTROUTING -s 172.24.0.0/24 -d 172.24.0.0/24 -o xnet \
            -m conntrack --ctorigdst 172.23.0.0/24 -j MASQUERADE
    fi
    if [[ $kind/$mode == ipvlan/l2 ]]; then
        filters=$(ns_exec tc filter show dev lab-parent egress pref 40000)
        grep -Fq 'match ac170000/ffffff00 at 16' <<< "$filters" &&
            grep -Fq 'Ingress Redirect to device xnet' <<< "$filters" || fail '未找到 Service 的 tc 重定向规则'
        filters=$(ns_exec tc filter show dev lab-parent egress pref 40001)
        grep -Fq 'dst_mac 02:00:00:00:00:fe' <<< "$filters" &&
            grep -Fq 'Ingress Redirect to device xnet' <<< "$filters" || fail '未找到默认网关的 tc 重定向规则'
    elif [[ $kind == ipvlan ]]; then
        [[ -z $(ns_exec tc filter show dev lab-parent egress) ]] || fail 'L3/L3S 不应安装 TC 重定向'
    fi

    kill -TERM "$pid"
    for ((i=0; i<100; i++)); do
        kill -0 "$pid" 2>/dev/null || break
        sleep 0.1
    done
    if kill -0 "$pid" 2>/dev/null; then fail '等待 SIGTERM 正常退出超时'; fi
    wait "$pid" || rc=$?
    pid=
    (( rc == 0 )) || fail "Agent 退出码为 $rc"
    [[ ! -e $subnet ]] || fail '退出后残留 subnet.json'
    if ip -n "$ns" link show dev xnet >/dev/null 2>&1; then fail '退出后残留 xnet 接口'; fi
    rules=$(ns_exec iptables -t nat -S)
    if grep -Eq 'XNET-(PRE|POST)ROUTING' <<< "$rules"; then fail '退出后残留 XNet 链或跳转'; fi
    ns_exec iptables -t nat -S KUBE-MARK-MASQ >/dev/null
    if [[ $kind == ipvlan ]]; then
        filters=$(ns_exec tc filter show dev lab-parent egress)
        [[ -z $filters ]] || fail '退出后残留 tc 过滤器'
    fi
    printf '通过：%s %s 启动与退出清理\n' "$kind" "$mode"
}

run_case macvlan bridge
run_case macvlan vepa
run_case ipvlan l2
printf '复用父接口，验证 ipvlan L2 再次启动\n'
run_case ipvlan l2
run_case ipvlan l3
run_case ipvlan l3s
