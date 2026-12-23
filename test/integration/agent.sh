#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
source ./lib/common.sh
source ./lib/topology.sh

init_test agent tc python3
setup_topology
# One Node exercises reconciliation with an empty snapshot of peers.
cp -- "$work/nodes.json" "$work/nodes.with-peer"
jq '.items |= map(select(.metadata.name == "a"))' "$work/nodes.json" >"$work/nodes.new"
mv -- "$work/nodes.new" "$work/nodes.json"
ip -n "$a" route add 198.51.100.0/24 via 192.0.2.1 proto static
add_foreign_table "$a"
table_shape "$a" ip xnet_test_foreign >"$work/foreign.before"

assert_foreign() {
    table_shape "$a" ip xnet_test_foreign | diff -u "$work/foreign.before" -
    ip -n "$a" route show proto static exact 198.51.100.0/24 | grep -F 'via 192.0.2.1 dev lab-parent'
}

run_case() {
    start_agent a -network-policy=false "$@"
    jq -e '. == {podCIDR: "172.24.0.0/21", nodeCIDR: "172.24.0.0/24",
                 serviceCIDR: "172.23.0.0/24", masterInterface: "lab-parent"}' "$work/a.json" >/dev/null
    assert_policy_disabled a
    assert_foreign
}

stop_case() {
    stop_process "${agent_pids[a]}"
    assert_agent_clean a
    assert_foreign
}

run_case -master-interface=lab-parent
stop_case
printf '复用父接口，验证自动发现接口及再次启动\n'
run_case

# Fail late in an atomic batch after deleting and recreating our table.
table_shape "$a" ip xnet_nat >"$work/nat.before"
if ip netns exec "$a" nft -f - >"$work/bad-nft.log" 2>&1 <<'NFT'; then
add table ip xnet_nat
delete table ip xnet_nat
add table ip xnet_nat
add chain ip xnet_nat postrouting { type nat hook postrouting priority 110; policy accept; }
add rule ip xnet_nat postrouting ip saddr 172.24.0.2 counter masquerade
delete chain ip xnet_nat missing_chain
NFT
    fail '接受了错误的 nft 事务'
fi
grep -Fq missing_chain "$work/bad-nft.log"
table_shape "$a" ip xnet_nat | diff -u "$work/nat.before" -
assert_foreign
stop_case

# Same add/delete transaction used by cleanup, even when the table is already absent.
for _ in 1 2; do
    ip netns exec "$a" nft -f - <<'NFT'
add table ip xnet_nat
delete table ip xnet_nat
NFT
    assert_no_table "$a" ip xnet_nat
    assert_foreign
done

agent_exited() { ! kill -0 "$1" 2>/dev/null; }
reject() {
    local want=$1 pid
    shift
    (exec_agent a -network-policy=false "$@") >"$work/reject.log" 2>&1 &
    pid=$!
    register_pid "$pid"
    wait_until 10 'Agent 拒绝无效配置' agent_exited "$pid"
    stop_process "$pid" TERM 1
    grep -Fq "$want" "$work/reject.log" || fail "未报告预期错误：$want"
    [[ ! -e $work/a.json ]] || fail '失败后残留 subnet.json'
}

reject 'find master device' -master-interface=missing-parent

# Same-named devices with the wrong type or mode must not be deleted.
ip -n "$a" link add xnet type veth peer name foreign-peer
reject 'refusing to delete xnet device'
ip -n "$a" link show dev xnet >/dev/null
ip -n "$a" link show dev foreign-peer >/dev/null
ip -n "$a" link del xnet
ip -n "$a" link add link lab-parent name xnet type ipvlan mode l2
reject 'refusing to delete xnet device'
ip -n "$a" -j -d link show dev xnet | jq -e '.[0].linkinfo.info_data.mode == "l2"' >/dev/null
ip -n "$a" link del xnet

# A failed nft invocation after SIGKILL must not publish or tear down the previous NAT table.
run_case
stop_process "${agent_pids[a]}" KILL 137
mkdir "$work/fail-bin"
printf '#!/bin/sh\nprintf "synthetic nft failure\\n" >&2\nexit 42\n' >"$work/fail-bin/nft"
chmod +x "$work/fail-bin/nft"
PATH="$work/fail-bin:$PATH" reject 'configure ip xnet_nat (nft -f -): exit status 42: synthetic nft failure'
if ip -n "$a" link show dev xnet >/dev/null 2>&1; then fail 'NAT 失败后残留本次创建的 xnet 接口'; fi
table_shape "$a" ip xnet_nat | diff -u "$work/nat.before" -
run_case
stop_case

# Switch only with no workload Pods and after the previous Agent has stopped.
start_agent a -network-policy=true
test -d "$work/a.json.policy"
ip netns exec "$a" nft list table inet xnet_policy >/dev/null
assert_foreign
stop_case
ip netns exec "$a" nft delete table inet xnet_policy
rmdir "$work/a.json.policy"
run_case
stop_case
# A route conflict is discovered after NAT was committed: now cleanup must remove the table.
mv -- "$work/nodes.with-peer" "$work/nodes.json"
ip -n "$a" route add 172.24.1.0/24 via 192.0.2.1 proto static
reject 'host-gw route conflicts with existing route'
assert_agent_clean a
ip -n "$a" route show proto static exact 172.24.1.0/24 | grep -F 'via 192.0.2.1 dev lab-parent'
assert_foreign
printf '通过：Kubernetes 启停、父接口发现、外部资源保护、策略切换、原子 NAT 和失败恢复\n'
