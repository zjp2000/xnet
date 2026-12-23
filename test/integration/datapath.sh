#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
source ./lib/topology.sh
source ./lib/cni.sh

init_test datapath tc python3 nft ping
setup_datapath
route_present "$a" 172.24.1.0/24 192.0.2.102
route_present "$b" 172.24.0.0/24 192.0.2.101
add_baseline_pods
cni CHECK a "$pa"

check_ping "$a" 172.24.0.2
check_ping "$pa" 172.24.0.1
check_ping "$pa" 172.24.0.3
check_ping "$pa" 172.24.1.2
check_ping "$pb" 172.24.0.2
check_ping "$pa" 192.0.2.1
listen_tcp "$ext"
dial 192.0.2.1 8081 allow
wait_until 5 '外部连接的 SNAT 地址' grep -x 192.0.2.101 "$work/$ext.log"

# Add / update / remove a peer without restarting either informer.
change_nodes() {
    jq "$1" "$work/nodes.json" >"$work/nodes.new"
    mv -- "$work/nodes.new" "$work/nodes.json"
}
change_nodes '.rv = "2" | .items += [{apiVersion:"v1",kind:"Node",metadata:{name:"c",resourceVersion:"2"},
    spec:{podCIDR:"172.24.2.0/24"},status:{addresses:[{type:"InternalIP",address:"192.0.2.103"}]}}]'
wait_until 10 'Node 新增路由' route_present "$a" 172.24.2.0/24 192.0.2.103
change_nodes '.rv = "3" | .items[2] |= (.metadata.resourceVersion = "3" | .status.addresses[0].address = "192.0.2.104")'
wait_until 10 'Node InternalIP 更新路由' route_present "$a" 172.24.2.0/24 192.0.2.104
! route_present "$a" 172.24.2.0/24 192.0.2.103 || fail '旧下一跳未删除'
change_nodes '.rv = "4" | .items[2] |= (.metadata.resourceVersion = "4" | .spec.podCIDR = "172.24.3.0/24")'
wait_until 10 'Node PodCIDR 更新路由' route_present "$a" 172.24.3.0/24 192.0.2.104
wait_until 10 '旧 PodCIDR 消失' no_owned_route "$a" 172.24.2.0/24
change_nodes '.rv = "5" | .items |= map(select(.metadata.name != "c"))'
wait_until 10 'Node 删除路由' no_owned_route "$a" 172.24.3.0/24

stop_process "${agent_pids[a]}" KILL 137
start_agent a -network-policy=false
route_present "$a" 172.24.1.0/24 192.0.2.102
ip -n "$a" -j -4 addr show dev xnet | jq -e '.[0].addr_info | length == 1 and .[0].local == "172.24.0.1"' >/dev/null
ip netns exec "$a" iptables -t nat -S POSTROUTING | awk '/-j XNET-POSTROUTING$/ {n++} END {exit(n != 1)}'
ip netns exec "$a" iptables -t nat -S XNET-POSTROUTING | awk '/^-A / {n++} END {exit(n != 2)}'
check_ping "$pa" 172.24.1.2
dial 192.0.2.1 8081 allow
add_pod a "$late" 172.24.0.4
check_ping "$late" 172.24.1.2
ip netns del "$late"
for i in "${!namespaces[@]}"; do
    if [[ ${namespaces[i]} == "$late" ]]; then unset 'namespaces[i]'; fi
done
cni DEL a "$late"
cni DEL a "$late"
assert_pod_removed "$late"
assert_ipam_released 172.24.0.4

# Wait for all concurrent ADDs before checking both delegate caches and IPAM.
new_ns "$name-par1"
new_ns "$name-par2"
jobs=()
for pod in "$name-par1" "$name-par2"; do
    cni ADD a "$pod" >"$work/$pod.json" &
    jobs+=("$!")
    register_pid "$!"
done
add_failed=0
for pid in "${jobs[@]}"; do
    wait "$pid" || add_failed=1
    forget_pid "$pid"
done
(( add_failed == 0 )) || fail '并发 ADD 失败'
jq -es 'length == 2 and (map(.ips[0].address) | unique | length == 2)' "$work/$name-par"[12].json >/dev/null
for pod in "$name-par1" "$name-par2"; do
    result=$(<"$work/$pod.json")
    assert_pod "$pod" "$result"
    address=$(jq -er '.ips[0].address | split("/")[0]' <<<"$result")
    [[ -s /var/lib/cni/networks/$name/$address ]] || fail "缺少 $pod 的 IPAM 租约：$address"
    [[ -s $work/cache/$pod ]] || fail "缺少 $pod 的缓存"
    check_ping "$pod" 172.24.1.2
    cni DEL a "$pod"
    assert_pod_removed "$pod"
done

remove_baseline_pods
assert_rollback
stop_agents_and_assert_clean
printf '通过：IPvLAN L3S、Host-GW、SNAT、异常恢复及 CNI 生命周期\n'
