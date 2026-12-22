#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
unset XNET_FILES_TO_COPY_ON_BOOT

fail() { printf 'xnetd 测试失败：%s\n' "$*" >&2; exit 1; }

(( EUID == 0 )) || fail '需要 root，请在 Linux 测试虚拟机运行 make test-xnetd'
for tool in ip iptables tc jq timeout; do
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
ip -n "$ns" addr add 192.0.2.101/24 dev lab-parent
ip -n "$ns" route add default via 192.0.2.1
# Seed an obsolete XNet chain; the unrelated target chain must survive.
ns_exec iptables -t nat -N KUBE-MARK-MASQ
ns_exec iptables -t nat -N XNET-PREROUTING
ns_exec iptables -t nat -A XNET-PREROUTING -j KUBE-MARK-MASQ
ns_exec iptables -t nat -A PREROUTING -j XNET-PREROUTING

agent_args=(-master-interface=lab-parent -pod-cidr=172.24.0.0/21 -node-cidr=172.24.0.0/24
    -service-cidr=172.23.0.0/24 -subnet-file="$subnet")

run_case() {
    local i rc=0 rules
    printf '测试 IPvLAN L3S\n'
    ip netns exec "$ns" "$agent" "${agent_args[@]}" "$@" >"$log" 2>&1 &
    pid=$!
    for ((i=0; i<100; i++)); do
        kill -0 "$pid" 2>/dev/null || fail 'Agent 在发布子网前退出'
        [[ -s $subnet ]] && break
        sleep 0.1
    done
    [[ -s $subnet ]] || fail '等待 subnet.json 超时'
    jq -e '
        . == {podCIDR: "172.24.0.0/21", nodeCIDR: "172.24.0.0/24",
              serviceCIDR: "172.23.0.0/24", masterInterface: "lab-parent"}
    ' "$subnet" >/dev/null || fail 'subnet.json 与启动参数不一致'
    ip -n "$ns" -j -d -4 addr show dev xnet | jq -e '
        .[0] | .linkinfo.info_kind == "ipvlan" and .linkinfo.info_data.mode == "l3s" and
        any(.addr_info[]; .local == "172.24.0.1" and .prefixlen == 24)
    ' >/dev/null || fail 'xnet 的设备类型、模式或地址不符'
    if ns_exec iptables -t nat -S XNET-PREROUTING >/dev/null 2>&1; then
        fail 'L3S 不应安装旧 Service 接管规则'
    fi
    ns_exec iptables -t nat -C POSTROUTING -j XNET-POSTROUTING
    ns_exec iptables -t nat -C XNET-POSTROUTING -s 172.24.0.0/24 -o lab-parent ! -d 172.24.0.0/21 \
        -m addrtype ! --src-type LOCAL -m conntrack ! --ctorigdst 172.23.0.0/24 -j MASQUERADE
    ns_exec iptables -t nat -C XNET-POSTROUTING -s 172.24.0.0/24 -d 172.24.0.0/24 -o xnet \
        -m conntrack --ctorigdst 172.23.0.0/24 -j MASQUERADE
    [[ -z $(ns_exec tc filter show dev lab-parent egress) ]] || fail '不应安装 TC 重定向'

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
    [[ -z $(ns_exec tc filter show dev lab-parent egress) ]] || fail '退出后残留 tc 过滤器'
    [[ -z $(ip -n "$ns" route show proto 200) ]] || fail '退出后残留 Host-GW 路由'
    printf '通过：IPvLAN L3S 启动与退出清理\n'
}

run_case
printf '复用父接口，验证自动发现接口及再次启动\n'
run_case -master-interface=

reject() {
    local want=$1
    shift
    if ns_exec timeout 10 "$agent" "${agent_args[@]}" "$@" >"$log" 2>&1; then
        fail "接受了非法配置：$*"
    fi
    grep -Fq "$want" "$log" || fail "未报告预期错误：$want"
    [[ ! -e $subnet ]] || fail '失败后残留 subnet.json'
}

reject 'nodeCIDR must be an IPv4 CIDR' -node-cidr=bad
reject 'no addresses left' -node-cidr=172.24.0.0/31
reject 'serviceCIDR must be an IPv4 CIDR' -service-cidr=fd00::/64
reject 'find master device' -master-interface=missing-parent

# A foreign link and an old-mode link must survive a failed initialization.
ip -n "$ns" link add xnet type veth peer name foreign-peer
reject 'refusing to delete xnet device'
ip -n "$ns" link show dev xnet >/dev/null
ip -n "$ns" link show dev foreign-peer >/dev/null
ip -n "$ns" link del xnet
ip -n "$ns" link add link lab-parent name xnet type ipvlan mode l2
reject 'refusing to delete xnet device'
ip -n "$ns" -j -d link show dev xnet | jq -e '.[0].linkinfo.info_data.mode == "l2"' >/dev/null
ip -n "$ns" link del xnet
printf '通过：非法配置与同名设备保护\n'
