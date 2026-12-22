#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
source ./lib/topology.sh
source ./lib/cni.sh

init_test hooks tc python3 nft ping
require_cni
setup_topology
start_agent a -network-policy=false
start_agent b -network-policy=false
assert_policy_disabled a
assert_policy_disabled b
add_baseline_pods
listen_tcp "$pa2"
listen_tcp "$pb"
service_dnat tcp

add_probe() {
    local ns=$1 hook=$2 match=$3
    ip netns exec "$ns" nft -f - <<NFT
add table ip xnet_policy_probe
add chain ip xnet_policy_probe $hook { type filter hook $hook priority filter; policy accept; }
add rule ip xnet_policy_probe $hook $match counter drop
NFT
}
delete_probe() { ip netns exec "$1" nft delete table ip xnet_policy_probe; }
probe() {
    local ns=$1 hook=$2 match=$3 dst=$4 port=$5 from=${6:-$pa}
    dial_from "$from" "$dst" "$port" allow || fail "安装规则前 $dst:$port 不通"
    add_probe "$ns" "$hook" "$match"
    dial_from "$from" "$dst" "$port" drop || fail "$ns/$hook 未阻断 $dst:$port"
    ip netns exec "$ns" nft -j list chain ip xnet_policy_probe "$hook" |
        jq -e 'any(.nftables[].rule?.expr[]?; (.counter.packets // 0) > 0)' >/dev/null ||
        fail "$ns/$hook 的阻断规则计数为零"
    delete_probe "$ns"
    dial_from "$from" "$dst" "$port" allow || fail "撤销规则后 $dst:$port 不通"
    printf '  已验证 %s: %s（%s:%s）\n' "${ns#"$name-"}" "$hook" "$dst" "$port"
}

local_pair='ip saddr 172.24.0.2 ip daddr 172.24.0.3 tcp dport 8081'
remote_pair='ip saddr 172.24.0.2 ip daddr 172.24.1.2 tcp dport 8081'
for hook in input output forward; do add_probe "$a" "$hook" "$local_pair"; done
dial 172.24.0.3 8081 allow || fail '同节点直投意外经过宿主机过滤钩子'
delete_probe "$a"
add_probe "$pb" input "$remote_pair"
dial 172.24.1.2 8081 allow || fail '跨节点入站意外经过目标 Pod 的 INPUT'
delete_probe "$pb"

probe "$pa" output "$local_pair" 172.24.0.3 8081
probe "$pa2" input "$local_pair" 172.24.0.3 8081
probe "$a" output "$remote_pair" 172.24.1.2 8081
probe "$b" input "$remote_pair" 172.24.1.2 8081
# The source node still sees the Pod's original source IP and can match the
# translated destination IP and port here, before any hairpin SNAT.
probe "$a" output "$local_pair ct original ip daddr 172.23.0.10" 172.23.0.10 8080
probe "$pa2" input 'ip saddr 172.24.0.1 ip daddr 172.24.0.3 tcp dport 8081' 172.23.0.10 8080
probe "$a" output "$remote_pair ct original ip daddr 172.23.0.11" 172.23.0.11 8080
probe "$b" input "$remote_pair" 172.23.0.11 8080
listen_tcp "$ext"
probe "$a" output 'ip saddr 172.24.0.2 ip daddr 192.0.2.1 tcp dport 8081' 192.0.2.1 8081
ip -n "$ext" route add 172.24.0.0/24 via 192.0.2.101
probe "$a" input 'ip saddr 192.0.2.1 ip daddr 172.24.0.3 tcp dport 8081' 172.24.0.3 8081 "$ext"
printf '通过：IPvLAN L3S 的 nftables 策略挂点验证\n'
remove_baseline_pods
stop_process "${agent_pids[a]}"
stop_process "${agent_pids[b]}"
assert_agent_clean a
assert_agent_clean b
