#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
source ./lib/topology.sh
source ./lib/cni.sh

init_test datapath tc python3 ping
setup_datapath
route_present "$a" 172.24.1.0/24 192.0.2.102
route_present "$b" 172.24.0.0/24 192.0.2.101
add_baseline_pods
cp -- "$work/cache/$pa" "$work/check-cache.before"
cni CHECK a "$pa"
cmp -s "$work/check-cache.before" "$work/cache/$pa" || fail '成功 CHECK 修改了 Delegate Cache'
[[ -s /var/lib/cni/networks/$name/172.24.0.2 ]] || fail 'CHECK 释放了 host-local 租约'
ip -n "$pa" route del default dev eth0
if cni CHECK a "$pa" >"$work/check-drift.log" 2>&1; then
    fail '删除直连默认路由后 CHECK 应失败'
fi
grep -F 'Expected Route' "$work/check-drift.log" >/dev/null || fail 'CHECK 未报告默认路由缺失'
[[ -z $(ip -n "$pa" -4 route show default) ]] || fail 'CHECK 修复了被删除的默认路由'
cmp -s "$work/check-cache.before" "$work/cache/$pa" || fail '失败 CHECK 修改了 Delegate Cache'
[[ -s /var/lib/cni/networks/$name/172.24.0.2 ]] || fail '失败 CHECK 释放了 host-local 租约'
ip -n "$pa" route add default dev eth0 scope link
cni CHECK a "$pa"

check_ping "$a" 172.24.0.2
check_ping "$pa" 172.24.0.1
check_ping "$pa" 172.24.0.3
check_ping "$pa" 172.24.1.2
check_ping "$pb" 172.24.0.2
check_ping "$pa" 192.0.2.1
for ns in "$pa" "$pa2" "$pb" "$ext"; do listen_tcp "$ns"; done
service_dnat
check_nat_flow "$pa" "$local_backend" 8081 "$pa2" 172.24.0.2 0 0
check_nat_flow "$pa" "$remote_backend" 8081 "$pb" 172.24.0.2 0 0
check_nat_flow "$pb" 172.24.0.2 8081 "$pa" "$remote_backend" 0 0
check_nat_flow "$pa" "$external_host" 8081 "$ext" 192.0.2.101 1 0
check_nat_flow "$pa" "$local_service" 8080 "$pa2" 172.24.0.1 0 1
check_nat_flow "$pa" "$remote_service" 8080 "$pb" 172.24.0.2 0 0

# Return path for the two probes whose source address must not be masqueraded.
ip -n "$ext" route add 172.24.0.0/24 via 192.0.2.101
check_nat_flow "$a" "$external_host" 8081 "$ext" 172.24.0.1 0 0 172.24.0.1
external_service=172.23.0.12
ip netns exec "$a" nft add rule ip xnet_test_service output ip daddr "$external_service" tcp dport 8080 dnat to "$external_host:8081"
check_nat_flow "$pa" "$external_service" 8080 "$ext" 172.24.0.2 0 0
nat_before=$(nat_packets "$a")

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
nat_after=$(nat_packets "$a")
[[ $nat_before == "$nat_after" ]] || fail 'Node 事件重建了 NAT 规则'

ip -n "$a" -4 route del 172.24.1.0/24 via 192.0.2.102 dev lab-parent proto 200
wait_until 75 '无 Node 事件的周期修复' route_present "$a" 172.24.1.0/24 192.0.2.102
printf '无 Node 事件的周期修复：'
assert_peer_route_retained a
check_ping "$pa" 172.24.1.2

stop_process "${agent_pids[a]}" KILL 137
printf 'KILL 后：'
assert_peer_route_retained a
start_agent a -network-policy=false
route_present "$a" 172.24.1.0/24 192.0.2.102
ip -n "$a" -j -4 addr show dev xnet | jq -e '.[0].addr_info | length == 1 and .[0].local == "172.24.0.1"' >/dev/null
assert_policy_disabled a
check_ping "$pa" 172.24.1.2
check_nat_flow "$pa" "$external_host" 8081 "$ext" 192.0.2.101 1 0
check_nat_flow "$pa" "$local_service" 8080 "$pa2" 172.24.0.1 0 1
clear_service_dnat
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
output_pod=$name-output
new_ns "$output_pod"
output_plugins=$work/output-plugins
mkdir -p "$output_plugins"
real_ipvlan='' real_host_local=''
IFS=: read -ra plugin_dirs <<<"$CNI_PATH"
for plugin_dir in "${plugin_dirs[@]}"; do
    [[ -x $plugin_dir/ipvlan && -z $real_ipvlan ]] && real_ipvlan=$plugin_dir/ipvlan
    [[ -x $plugin_dir/host-local && -z $real_host_local ]] && real_host_local=$plugin_dir/host-local
done
[[ -n $real_ipvlan && -n $real_host_local ]] || fail '输出故障测试找不到标准 CNI 插件'
ln -s "$real_host_local" "$output_plugins/host-local"
cat >"$output_plugins/ipvlan" <<'SH'
#!/bin/sh
printf '%s\n' "$CNI_COMMAND" >>"$PLUGIN_LOG"
exec "$REAL_IPVLAN"
SH
chmod 0755 "$output_plugins/ipvlan"
if jq -n --arg name "$name" --arg file "$work/a.json" --arg dir "$work/cache" \
    '{cniVersion:"1.0.0",name:$name,type:"xnet",subnetFile:$file,dataDir:$dir}' |
    timeout 25 ip netns exec "$a" env CNI_PATH="$output_plugins" REAL_IPVLAN="$real_ipvlan" PLUGIN_LOG="$work/output-plugin.log" \
        CNI_COMMAND=ADD CNI_CONTAINERID="$output_pod" CNI_ARGS=IgnoreUnknown=1 \
        CNI_NETNS="/var/run/netns/$output_pod" CNI_IFNAME=eth0 "$bin_dir/xnet" >/dev/full 2>"$work/output-failure.log"; then
    fail 'CNI 输出失败时 ADD 应回滚'
fi
[[ $(<"$work/output-plugin.log") == $'ADD\nDEL' ]] || fail '输出失败未调用 Delegate ADD/DEL 各一次'
grep -F 'Error writing error JSON to stdout' "$work/output-failure.log" >/dev/null || fail '未触发 CNI stdout 写入失败'
assert_pod_removed "$output_pod"
assert_ipam_released ""
stop_agents_and_cleanup_routes
printf '通过：IPvLAN L3S、Host-GW、SNAT、异常恢复及 CNI 生命周期\n'
