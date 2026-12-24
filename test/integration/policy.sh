#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
source ./lib/topology.sh
source ./lib/cni.sh

init_test policy tc python3 ping
require_cni
setup_topology
add_foreign_table "$a"
table_shape "$a" ip xnet_test_foreign >"$work/foreign.before"
start_agent a -network-policy=true
start_agent b # Kubernetes default: enabled without the flag.
for node in a b; do
    jq -e --arg dir "$work/$node.json.policy" '.policyDir == $dir' "$work/$node.json" >/dev/null
    ip netns exec "${!node}" nft list table inet xnet_policy >/dev/null
done
add_baseline_pods
cp -- "$work/cache/$pa" "$work/policy-check-cache.before"
cni CHECK a "$pa"
cmp -s "$work/policy-check-cache.before" "$work/cache/$pa" || fail '策略 CHECK 修改了 Delegate Cache'
cni CHECK a "$pa2"
cni CHECK b "$pb"
listen_tcp "$pa"
listen_tcp "$pa2"
listen_tcp "$pb"
listen_tcp "$ext"
service_dnat
check_nat_flow "$pa" "$external_host" 8081 "$ext" 192.0.2.101 1 0
check_nat_flow "$pa" "$local_service" 8080 "$pa2" 172.24.0.1 0 1

update_policies() {
    jq -c --arg rv "$1" '{rv:$rv,items: map({apiVersion:"networking.k8s.io/v1",kind:"NetworkPolicy",
        metadata:{name:.name, namespace:"lab", resourceVersion:$rv}, spec:.spec})}' > "$work/policies.new"
    mv "$work/policies.new" "$work/policies.json"
}
wait_dial() { wait_until 15 "策略收敛：$*" dial "$@"; }
check_paths() {
    local expected=$1
    wait_dial 172.24.0.3 8081 "$expected"
    wait_dial 172.24.1.2 8081 "$expected"
    wait_dial 172.23.0.10 8080 "$expected"
    wait_dial 172.23.0.11 8080 "$expected"
}
# Default allow, default deny and bidirectional NamedPort allow on all four paths.
deny_policy='[{"name":"deny","spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}}]'
check_paths allow
dial_from "$pa2" 172.24.0.2 8081 allow
# Force a Ready write failure after the rule transactions, then recover without an API event.
record=$(jq -er '.xnetPolicyRecord' "$work/cache/$pa")
ready_path=$work/a.json.policy/$record.ready
expected_ack=ok:$(jq -er '.Ticket' "$work/a.json.policy/$record.json")
ln -s "$work" "$work/a.json.policy/.blocked-ready"
mv -Tf "$work/a.json.policy/.blocked-ready" "$ready_path"
update_policies 2 <<<"$deny_policy"
check_paths drop
table_shape "$a" ip xnet_test_foreign | diff -u "$work/foreign.before" -
[[ $(nat_packets "$a" | cut -f1) == 1 ]] || fail '策略更新重置了 NAT 计数'
wait_until 15 'Ready 写入失败' grep -F -- "$ready_path" "$work/agent-a.log"
rm -- "$ready_path"
wait_until 15 '无新 API 事件时重试 Ready' grep -Fx -- "$expected_ack" "$ready_path"
check_ping "$pa" 172.24.0.1 # Traffic to the Pod's own node stays allowed.
# First controlled connection after CNI ADD, not a probe of ADD's internal window.
add_pod a "$late" 172.24.0.4
dial_from "$late" 172.24.0.3 8081 drop || fail '新 Pod 的首条受控连接未被默认拒绝'
ip netns exec "$late" nft -j list chain inet xnet_policy outgoing |
    jq -e 'any(.nftables[].rule?.expr[]?; (.counter.packets // 0) > 0)' >/dev/null
cni DEL a "$late"
assert_pod_removed "$late"
assert_ipam_released 172.24.0.4
cat > "$work/allow-policies.json" <<'JSON'
[
 {"name":"deny","spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}},
 {"name":"send","spec":{"podSelector":{"matchLabels":{"role":"client"}},"policyTypes":["Egress"],
   "egress":[{"to":[{"podSelector":{"matchLabels":{"role":"server"}}}],"ports":[{"port":"web"}]}]}},
 {"name":"receive","spec":{"podSelector":{"matchLabels":{"role":"server"}},"policyTypes":["Ingress"],
   "ingress":[{"from":[{"podSelector":{"matchLabels":{"role":"client"}}}],"ports":[{"port":"web"}]}]}}
]
JSON
update_policies 3 < "$work/allow-policies.json"
check_paths allow
# Replies complete the allowed handshake despite reverse-direction isolation.
wait_until 15 '新建反向连接仍被隔离' dial_from "$pa2" 172.24.0.2 8081 drop

# Change only an existing policy's spec; unrelated chains and rules keep their handles.
unchanged_chains() {
    ip netns exec "$a" nft -a -s list chain inet xnet_policy host_out
    ip netns exec "$pa" nft -a -s list chain inet xnet_policy incoming
}
unchanged_chains > "$work/chains-before.nft"
jq 'map(if .name == "send" then .spec.egress[0].ports[0].port = "missing" else . end)' \
    "$work/allow-policies.json" | update_policies 4
check_paths drop
unchanged_chains > "$work/chains-after.nft"
cmp -s "$work/chains-before.nft" "$work/chains-after.nft" || fail '策略变更重建了未修改的 nftables 链或规则'
update_policies 5 < "$work/allow-policies.json"
check_paths allow
# Both Egress checks pass, but the local Service must still check Ingress before SNAT.
jq 'map(select(.name != "receive"))' "$work/allow-policies.json" | update_policies 6
check_paths drop
update_policies 7 < "$work/allow-policies.json"
check_paths allow

# A target-label change creates a group; subsequent peer-only changes keep its layout.
update_policies 8 <<'JSON'
[{"name":"lock","spec":{"podSelector":{"matchLabels":{"role":"locked"}},"policyTypes":["Egress"],
  "egress":[{"to":[{"namespaceSelector":{"matchLabels":{"access":"open"}},"podSelector":{"matchLabels":{"role":"server"}}}],
         "ports":[{"port":"web"}]}]}}]
JSON
wait_until 15 '未选中的源 Pod 恢复跨节点访问' dial_from "$pa2" 172.24.1.2 8081 allow
wait_dial 172.24.0.3 8081 allow
nft_layouts() {
    local ns
    for ns in "$a" "$b" "$pa" "$pa2" "$pb"; do
        ip netns exec "$ns" nft -a -s -t list table inet xnet_policy
    done
}
# No target on either node yet: there must be no policy-specific object.
no_policy_objects() {
    ip netns exec "$1" nft -j list table inet xnet_policy |
        jq -e '([.nftables[].chain? | select(. != null)] | length == 5) and ([.nftables[].set? | select(. != null)] | length == 0)' >/dev/null
}
for node in "$a" "$b"; do
    wait_until 15 '未命中本地目标的策略不创建对象' no_policy_objects "$node"
done
jq --arg pod "$pa" '.rv = "2" | (.items[] | select(.metadata.name == $pod) | .metadata) |=
    (.resourceVersion = "2" | .labels.role = "locked")' "$work/pods.json" > "$work/pods.new"
mv "$work/pods.new" "$work/pods.json"
# The client entered an isolated group, but its peer set is still empty.
check_paths drop
ip netns exec "$a" nft list map inet xnet_policy egress_by_pod_ip | grep -F '172.24.0.2 : goto eg_'
nft_layouts > "$work/before.nft"
set_namespace_access() {
    jq --arg rv "$1" --arg access "$2" '.rv = $rv | .items[0].metadata |=
        (.resourceVersion = $rv | .labels.access = $access)' "$work/namespaces.json" > "$work/namespaces.new"
    mv "$work/namespaces.new" "$work/namespaces.json"
}
set_namespace_access 2 open
wait_dial 172.24.0.3 8081 allow
wait_dial 172.24.1.2 8081 allow
set_namespace_access 3 closed
wait_dial 172.24.0.3 8081 drop
wait_dial 172.24.1.2 8081 drop
nft_layouts > "$work/label.nft"
cmp -s "$work/before.nft" "$work/label.nft" || fail 'Namespace 标签变化重建了 nftables 对象'

# Isolate the two damaged paths: client-a is denied only by its own OUTPUT,
# while server-a has no egress restriction and is denied by node b's INPUT.
jq '.items | map({name:.metadata.name,spec}) + [{name:"guard",spec:{podSelector:{matchLabels:{role:"server"}},
    policyTypes:["Ingress"],ingress:[{from:[{podSelector:{matchLabels:{role:"locked"}}}]}]}}]' \
    "$work/policies.json" | update_policies 9
wait_until 15 '目标节点已执行 Ingress 拒绝' dial_from "$pa2" 172.24.1.2 8081 drop
local_ingress_bound() {
    ip netns exec "$a" nft list map inet xnet_policy ingress_by_pod_ip | grep -F '172.24.0.3 : goto ig_' &&
        ip netns exec "$pa2" nft -s list chain inet xnet_policy incoming | grep -F 'counter drop'
}
wait_until 15 '源节点及其 Pod 已同步 Ingress 策略' local_ingress_bound

# The idle audit must recover both damaged sites without API updates.
ip netns exec "$b" nft delete table inet xnet_policy
ip netns exec "$pa" nft flush chain inet xnet_policy outgoing
drift_repaired() {
    ip netns exec "$b" nft -s list chain inet xnet_policy host_in | grep -F 'jump incoming' &&
        ip netns exec "$pa" nft -s list chain inet xnet_policy outgoing | grep -F 'counter drop'
}
wait_until 40 '规则漂移修复' drift_repaired
wait_dial 172.24.0.3 8081 drop
wait_until 15 '修复后目标节点仍执行 Ingress 拒绝' dial_from "$pa2" 172.24.1.2 8081 drop
update_policies 10 <<<'[]'
check_paths allow
# Removing the last group must remove all references and its peer sets.
for node in "$a" "$b"; do
    wait_until 15 '最后一个组及集合已回收' no_policy_objects "$node"
done

# A locally assigned but unapproved source must be rejected in the host map
# and in its own Pod netns. Change only the API identity, retaining the registration.
set_client_uid() {
    jq --arg pod "$pa" --arg rv "$1" --arg uid "$2" '.rv = $rv | (.items[] | select(.metadata.name == $pod) | .metadata) |=
        (.resourceVersion = $rv | .uid = $uid)' "$work/pods.json" > "$work/pods.new"
    mv "$work/pods.new" "$work/pods.json"
}
set_client_uid 3 invalid-uid
check_paths drop
client_unbound() {
    local verdicts
    verdicts=$(ip netns exec "$a" nft list map inet xnet_policy egress_by_pod_ip) || return
    ! grep -Fq '172.24.0.2 :' <<<"$verdicts"
}
wait_until 15 '未批准 IP 不在分发表' client_unbound
set_client_uid 4 "uid-$pa"
check_paths allow

# Source guard remains active even when both directions bypass policy.
ip -n "$pa" addr add 172.24.0.50/32 dev eth0
ip netns exec "$pa" python3 - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("172.24.0.50", 0))
    sock.settimeout(1)
    try:
        sock.connect(("172.24.0.3", 8081))
    except TimeoutError:
        pass
    else:
        raise SystemExit("unexpected connection with forged source")
PY
ip netns exec "$pa" nft -j list chain inet xnet_policy pod_out |
    jq -e 'any(.nftables[].rule?.expr[]?; (.counter.packets // 0) > 0)' >/dev/null
ip -n "$pa" addr del 172.24.0.50/32 dev eth0
check_paths allow

# Reuse the same Pod name and IP with a different UID, then deliver the old DEL.
update_policies 11 <<'JSON'
[{"name":"late-only","spec":{"podSelector":{"matchLabels":{"role":"late"}},"policyTypes":["Egress"]}}]
JSON
add_pod a "$late" 172.24.0.4 "$late" "uid-$late" 172.24.0.4
dial_from "$late" 172.24.0.3 8081 drop
ip netns exec "$a" nft list map inet xnet_policy egress_by_pod_ip | grep -F '172.24.0.4 :'
cp -- "$work/cache/$late" "$work/delayed-cache.json"
old_record=$(jq -er '.xnetPolicyRecord' "$work/delayed-cache.json")
jq --arg pod "$late" '.rv = "5" | .items |= map(select(.metadata.name != $pod))' "$work/pods.json" >"$work/pods.new"
mv -- "$work/pods.new" "$work/pods.json"
old_verdict_removed() {
    local map
    map=$(ip netns exec "$a" nft list map inet xnet_policy egress_by_pod_ip) || return
    ! grep -Fq '172.24.0.4 :' <<<"$map"
}
wait_until 15 'Pod Delete 撤下原身份的 IP verdict' old_verdict_removed
cni DEL a "$late"
assert_pod_removed "$late"
assert_ipam_released 172.24.0.4
[[ ! -e $work/a.json.policy/$old_record.json && ! -e $work/a.json.policy/$old_record.ready ]]
jq --arg pod "$late" '.rv = "6" | .items += [{apiVersion:"v1",kind:"Pod",metadata:{name:$pod,namespace:"lab",
    uid:"replacement",resourceVersion:"6",labels:{role:"replacement"}},spec:{nodeName:"a",
    containers:[{name:"app",securityContext:{capabilities:{drop:["ALL"]}}}]},status:{podIP:"172.24.0.4",phase:"Running"}}]' \
    "$work/pods.json" >"$work/pods.new"
mv -- "$work/pods.new" "$work/pods.json"
replacement=$name-new
new_ns "$replacement"
add_pod a "$replacement" 172.24.0.4 "$late" replacement 172.24.0.4
new_record=$(jq -er '.xnetPolicyRecord' "$work/cache/$replacement")
[[ $old_record != "$new_record" ]]
cp -- "$work/delayed-cache.json" "$work/cache/$late"
cni DEL a "$late"
jq -e '.UID == "replacement" and .IP == "172.24.0.4"' "$work/a.json.policy/$new_record.json" >/dev/null
[[ -e $work/a.json.policy/$new_record.ready && -e /var/lib/cni/networks/$name/172.24.0.4 ]]
dial_from "$replacement" 172.24.0.3 8081 allow
cni DEL a "$replacement"
assert_pod_removed "$replacement"
assert_ipam_released 172.24.0.4

# The applied rules stay in force while the API is unavailable.
update_policies 12 <<<"$deny_policy"
wait_dial 172.24.0.3 8081 drop
stop_process "$api_pid" TERM 143
ip netns exec "$a" nft list table inet xnet_policy >/dev/null
dial 172.24.0.3 8081 drop
start_api
update_policies 13 <<<'[]'
wait_dial 172.24.0.3 8081 allow

# Graceful Agent stop withdraws the subnet file but retains applied policy.
update_policies 14 <<<"$deny_policy"
wait_dial 172.24.0.3 8081 drop
stop_process "${agent_pids[a]}"
assert_agent_resources_removed a
assert_peer_route_retained a
table_shape "$a" ip xnet_test_foreign | diff -u "$work/foreign.before" -
ip netns exec "$a" nft list table inet xnet_policy >/dev/null
dial 172.24.0.3 8081 drop
start_agent a -network-policy=true
dial 172.24.0.3 8081 drop
update_policies 15 <<<'[]'
wait_dial 172.24.0.3 8081 allow

# Reject unsafe Pods and roll back delegated resources with policy enabled.
remove_baseline_pods
if cni ADD a "$pa" "$pa-unsafe" >"$work/capabilities.log" 2>&1; then
    fail '未 drop ALL 的 Pod 不应通过 ADD'
fi
grep -F 'drop ALL capabilities' "$work/capabilities.log"
assert_pod_removed "$pa"
assert_ipam_released ""
assert_rollback
for node in a b; do
    records=$(find "$work/$node.json.policy" -maxdepth 1 -type f -print)
    [[ -z $records ]] || fail 'DEL 或回滚后残留 Endpoint 记录'
done
stop_agents_and_cleanup_routes
clear_service_dnat
table_shape "$a" ip xnet_test_foreign | diff -u "$work/foreign.before" -
for node in a b; do
    ip netns exec "${!node}" nft list table inet xnet_policy >/dev/null
done
printf '通过：NetworkPolicy 策略执行、增量更新、漂移修复、IP 复用及故障恢复\n'
