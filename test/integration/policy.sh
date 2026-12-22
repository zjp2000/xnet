#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
source ./lib/topology.sh
source ./lib/cni.sh

init_test policy tc python3 nft ping
require_cni
setup_topology
start_agent a -network-policy=true
start_agent b # Kubernetes default: enabled without the flag.
for node in a b; do
    jq -e --arg dir "$work/$node.json.policy" '.policyDir == $dir' "$work/$node.json" >/dev/null
    ip netns exec "${!node}" nft list table inet xnet_policy >/dev/null
done
add_baseline_pods
listen_tcp "$pa2"
listen_tcp "$pb"
service_dnat tcp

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
check_paths allow
update_policies 2 <<'JSON'
[{"name":"deny","spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}}]
JSON
check_paths drop
check_ping "$pa" 172.24.0.1 # Traffic to the Pod's own node stays allowed.
add_pod a "$late" 172.24.0.4
if ip netns exec "$late" ping -q -c 1 -W 1 172.24.0.3 >/dev/null; then
    fail '新 Pod 的首包绕过了默认拒绝'
fi
ip netns exec "$late" nft -j list chain inet xnet_policy outgoing |
    jq -e 'any(.nftables[].rule?.expr[]?; (.counter.packets // 0) > 0)' >/dev/null
cni DEL a "$late"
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
unchanged_chains() {
    ip netns exec "$a" nft -a -s list chain inet xnet_policy host_out
    ip netns exec "$pa" nft -a -s list chain inet xnet_policy incoming
}
unchanged_chains > "$work/chains-before.nft"
jq 'map(if .name == "send" then .spec.egress[0].ports[0].port = "missing" else . end)' \
    "$work/allow-policies.json" | update_policies 4
check_paths drop # Only an existing policy's spec changed.
unchanged_chains > "$work/chains-after.nft"
cmp -s "$work/chains-before.nft" "$work/chains-after.nft" || fail '策略变更重建了未修改的 nftables 链或规则'
update_policies 5 < "$work/allow-policies.json"
check_paths allow
jq 'map(select(.name != "send"))' "$work/allow-policies.json" | update_policies 6
check_paths drop # Egress still denies despite allowed ingress.
update_policies 7 < "$work/allow-policies.json"
check_paths allow
jq 'map(select(.name != "receive"))' "$work/allow-policies.json" | update_policies 8
check_paths drop # Ingress still denies despite allowed egress.
update_policies 9 <<'JSON'
[{"name":"lock","spec":{"podSelector":{"matchLabels":{"role":"locked"}},"policyTypes":["Egress"],
  "egress":[{"to":[{"namespaceSelector":{"matchLabels":{"access":"open"}},"podSelector":{"matchLabels":{"role":"server"}}}],
         "ports":[{"port":"web"}]}]}}]
JSON
check_paths allow # Unselected client does not hit the isolation set.
nft_layouts() {
    local ns
    for ns in "$a" "$b" "$pa" "$pa2" "$pb"; do
        ip netns exec "$ns" nft -a -s -t list table inet xnet_policy
    done
}
nft_layouts > "$work/before.nft"
jq --arg pod "$pa" '.rv = "2" | (.items[] | select(.metadata.name == $pod) | .metadata) |=
    (.resourceVersion = "2" | .labels.role = "locked")' "$work/pods.json" > "$work/pods.new"
mv "$work/pods.new" "$work/pods.json"
check_paths drop # Client entered the isolation set; its peer set is still empty.
nft_layouts > "$work/label.nft"
cmp -s "$work/before.nft" "$work/label.nft" || fail 'Pod 标签变化重建了 nftables 对象'
set_namespace_access() {
    jq --arg rv "$1" --arg access "$2" '.rv = $rv | .items[0].metadata |=
        (.resourceVersion = $rv | .labels.access = $access)' "$work/namespaces.json" > "$work/namespaces.new"
    mv "$work/namespaces.new" "$work/namespaces.json"
}
set_namespace_access 2 open
check_paths allow # Namespace selector now admits both named-port servers.
set_namespace_access 3 closed
check_paths drop
nft_layouts > "$work/label.nft"
cmp -s "$work/before.nft" "$work/label.nft" || fail 'Namespace 标签变化重建了 nftables 对象'

# The idle audit must recover both a missing host table and an edited Pod table.
ip netns exec "$b" nft delete table inet xnet_policy
ip netns exec "$pa" nft flush chain inet xnet_policy outgoing
drift_repaired() {
    ip netns exec "$b" nft list chain inet xnet_policy host_in &&
        ip netns exec "$pa" nft -s list chain inet xnet_policy outgoing | grep 'counter drop'
}
wait_until 40 '规则漂移修复' drift_repaired
check_paths drop
update_policies 10 <<<'[]'
check_paths allow
printf '通过：NetworkPolicy 默认拒绝、允许规则叠加、连接回包、链和成员增量更新、漂移修复和删除恢复\n'

# Test original policy membership, union and port matching on translated endpoints.
update_policies 11 <<'JSON'
[{"name":"range","spec":{"podSelector":{"matchLabels":{"role":"locked"}},"policyTypes":["Egress"],
  "egress":[{"to":[{"ipBlock":{"cidr":"172.24.0.0/21","except":["172.24.1.2/32"]}}],
              "ports":[{"port":8080,"endPort":8082}]}]}}]
JSON
wait_dial 172.24.0.3 8081 allow
wait_dial 172.24.1.2 8081 drop
wait_dial 172.23.0.10 8080 allow
wait_dial 172.23.0.11 8080 drop
listen_tcp "$pa2" 8083
wait_dial 172.24.0.3 8083 drop
jq '.items | map({name:.metadata.name,spec}) + [{name:"union",spec:{podSelector:{matchLabels:{role:"locked"}},
    policyTypes:["Egress"],egress:[{to:[{ipBlock:{cidr:"172.24.1.2/32"}}],ports:[{port:8081}]}]}}]' \
    "$work/policies.json" | update_policies 12
check_paths allow
wait_dial 172.24.0.3 8083 drop

update_policies 13 <<'JSON'
[{"name":"late-only","spec":{"podSelector":{"matchLabels":{"role":"late"}},"policyTypes":["Egress"]}}]
JSON
add_pod a "$late" 172.24.0.4 "$late" "uid-$late" 172.24.0.4
dial_from "$late" 172.24.0.3 8081 drop
ip netns exec "$a" nft list map inet xnet_policy egress_by_pod_ip | grep -F '172.24.0.4 :'
cp -- "$work/cache/$late" "$work/delayed-cache.json"
old_record=$(jq -er '.xnetPolicyRecord' "$work/delayed-cache.json")
jq --arg pod "$late" '.rv = "3" | .items |= map(select(.metadata.name != $pod))' "$work/pods.json" >"$work/pods.new"
mv -- "$work/pods.new" "$work/pods.json"
old_verdict_removed() {
    local map
    map=$(ip netns exec "$a" nft list map inet xnet_policy egress_by_pod_ip) || return
    ! grep -Fq '172.24.0.4 :' <<<"$map"
}
wait_until 15 'Pod Delete 撤下原身份的 IP verdict' old_verdict_removed
cni DEL a "$late"
assert_ipam_released 172.24.0.4
[[ ! -e $work/a.json.policy/$old_record.json && ! -e $work/a.json.policy/$old_record.ready ]]
jq --arg pod "$late" '.rv = "4" | .items += [{apiVersion:"v1",kind:"Pod",metadata:{name:$pod,namespace:"lab",
    uid:"replacement",resourceVersion:"4",labels:{role:"replacement"}},spec:{nodeName:"a",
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
assert_ipam_released 172.24.0.4

update_policies 14 <<'JSON'
[{"name":"deny","spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}}]
JSON
check_paths drop
stop_process "$api_pid" TERM 143
# While no watch connection is available, the applied policy remains in force.
dial 172.24.0.3 8081 drop
ip netns exec "$a" nft list table inet xnet_policy >/dev/null
start_api
update_policies 15 <<<'[]'
check_paths allow
update_policies 16 <<'JSON'
[{"name":"deny","spec":{"podSelector":{},"policyTypes":["Ingress","Egress"]}}]
JSON
check_paths drop
stop_process "${agent_pids[a]}"
[[ ! -e $work/a.json ]]
ip netns exec "$a" nft list table inet xnet_policy >/dev/null
dial 172.24.0.3 8081 drop
start_agent a -network-policy=true
check_paths drop
update_policies 17 <<<'[]'
check_paths allow

remove_baseline_pods
if cni ADD a "$pa" "$pa-unsafe" >"$work/capabilities.log" 2>&1; then
    fail '未 drop ALL 的 Pod 不应通过 ADD'
fi
grep -F 'drop ALL capabilities' "$work/capabilities.log"
assert_pod_removed "$pa"
assert_ipam_released ""
assert_rollback
stop_process "${agent_pids[a]}"
stop_process "${agent_pids[b]}"
for node in a b; do
    ip netns exec "${!node}" nft list table inet xnet_policy >/dev/null
    [[ -z $(find "$work/$node.json.policy" -maxdepth 1 -type f -print) ]] || fail 'DEL 后残留 Endpoint 记录'
    assert_agent_clean "$node"
done
printf '通过：IPBlock、端口范围、并集、IP 复用、API 中断和 Agent 恢复\n'
