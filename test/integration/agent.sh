#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
init_test agent tc
ns=$name-agent
subnet=$work/subnet.json
log=$work/agent.log
agent=$bin_dir/xnetd

ns_exec() { ip netns exec "$ns" "$@"; }
new_ns "$ns"
ip -n "$ns" link add lab-parent type veth peer name lab-peer
ip -n "$ns" link set lab-parent up
ip -n "$ns" link set lab-peer up
ip -n "$ns" addr add 192.0.2.101/24 dev lab-parent
ip -n "$ns" route add default via 192.0.2.1
# Foreign resources must survive startup and teardown.
ns_exec iptables -t nat -N FOREIGN-NAT
ns_exec iptables -t nat -A PREROUTING -j FOREIGN-NAT
ns_exec iptables -t nat -S PREROUTING > "$work/prerouting.before"

agent_args=(-master-interface=lab-parent -pod-cidr=172.24.0.0/21 -node-cidr=172.24.0.0/24
    -service-cidr=172.23.0.0/24 -subnet-file="$subnet")

run_case() {
    local pid rules
    printf '测试 IPvLAN L3S\n'
    ip netns exec "$ns" "$agent" "${agent_args[@]}" "$@" >>"$log" 2>&1 &
    pid=$!
    register_pid "$pid"
    wait_until 10 'Standalone 发布 subnet.json' test -s "$subnet"
    jq -e '
        . == {podCIDR: "172.24.0.0/21", nodeCIDR: "172.24.0.0/24",
              serviceCIDR: "172.23.0.0/24", masterInterface: "lab-parent"}
    ' "$subnet" >/dev/null || fail 'subnet.json 与启动参数不一致'
    ip -n "$ns" -j -d -4 addr show dev xnet | jq -e '
        .[0] | .linkinfo.info_kind == "ipvlan" and .linkinfo.info_data.mode == "l3s" and
        any(.addr_info[]; .local == "172.24.0.1" and .prefixlen == 24)
    ' >/dev/null || fail 'xnet 的设备类型、模式或地址不符'
    ns_exec iptables -t nat -S PREROUTING | diff -u "$work/prerouting.before" -
    [[ ! -e $subnet.policy ]] || fail 'Standalone 默认不应创建策略目录'
    ns_exec iptables -t nat -C POSTROUTING -j XNET-POSTROUTING
    ns_exec iptables -t nat -C XNET-POSTROUTING -s 172.24.0.0/24 -o lab-parent ! -d 172.24.0.0/21 \
        -m addrtype ! --src-type LOCAL -m conntrack ! --ctorigdst 172.23.0.0/24 -j MASQUERADE
    ns_exec iptables -t nat -C XNET-POSTROUTING -s 172.24.0.0/24 -d 172.24.0.0/24 -o xnet \
        -m conntrack --ctorigdst 172.23.0.0/24 -j MASQUERADE
    [[ -z $(ns_exec tc filter show dev lab-parent egress) ]] || fail '不应安装 TC 重定向'

    stop_process "$pid"
    [[ ! -e $subnet ]] || fail '退出后残留 subnet.json'
    if ip -n "$ns" link show dev xnet >/dev/null 2>&1; then fail '退出后残留 xnet 接口'; fi
    rules=$(ns_exec iptables -t nat -S)
    if grep -Fq XNET-POSTROUTING <<< "$rules"; then fail '退出后残留 XNet 链或跳转'; fi
    ns_exec iptables -t nat -S PREROUTING | diff -u "$work/prerouting.before" -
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

reject 'NetworkPolicy requires Kubernetes configuration' -network-policy=true

# Same-named devices with the wrong type or mode must not be deleted.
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
