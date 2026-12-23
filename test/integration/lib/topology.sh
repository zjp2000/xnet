#!/usr/bin/env bash
set -euo pipefail

setup_topology() {
    local node host ns
    declare -gA agent_pids=()
    a=$name-a; b=$name-b; ext=$name-ext
    pa=$name-pa; pa2=$name-pa2; pb=$name-pb; late=$name-late
    for ns in "$a" "$b" "$ext" "$pa" "$pa2" "$pb" "$late"; do new_ns "$ns"; done
    local_service=172.23.0.10; remote_service=172.23.0.11
    local_backend=172.24.0.3; remote_backend=172.24.1.2; external_host=192.0.2.1
    ip -n "$ext" link add br0 type bridge
    ip -n "$ext" addr add "$external_host/24" dev br0
    ip -n "$ext" link set br0 up
    for node in a b; do
        ns=${!node}; host=101; [[ $node == b ]] && host=102
        ip -n "$ns" link add lab-parent type veth peer name "uplink-$node" netns "$ext"
        ip -n "$ns" addr add "192.0.2.$host/24" dev lab-parent
        ip -n "$ns" link set lab-parent up
        ip -n "$ns" route add default via "$external_host"
        ip -n "$ext" link set "uplink-$node" master br0
        ip -n "$ext" link set "uplink-$node" up
    done
    python3 "$repo/test/integration/fixtures/apiserver.py" --init "$work" "$pa" "$pa2" "$pb" "$late"
    cat > "$work/kubeconfig" <<'YAML'
apiVersion: v1
kind: Config
clusters:
- name: lab
  cluster:
    server: http://192.0.2.1:8080
contexts:
- name: lab
  context:
    cluster: lab
    user: lab
current-context: lab
users:
- name: lab
  user: {}
YAML
    start_api
}

start_api() {
    ip netns exec "$ext" python3 -u "$repo/test/integration/fixtures/apiserver.py" "$work" >>"$work/apiserver.log" 2>&1 &
    api_pid=$!
    register_pid "$api_pid"
    wait_until 10 'Kubernetes API fixture' ip netns exec "$ext" python3 -c 'import socket, sys; socket.create_connection((sys.argv[1],8080),0.2).close()' "$external_host"
}

agent_ready() {
    local node=$1 pid=$2
    kill -0 "$pid" && grep -F 'Published subnet configuration' "$work/agent-$node.log" &&
        jq -e '.masterInterface == "lab-parent" and .podCIDR == "172.24.0.0/21" and
        .serviceCIDR == "172.23.0.0/24"' "$work/$node.json"
}

exec_agent() {
    local node=$1
    shift
    exec ip netns exec "${!node}" env NODE_NAME="$node" NO_PROXY=192.0.2.1 no_proxy=192.0.2.1 "$bin_dir/xnetd" \
        -kubeconfig-file="$work/kubeconfig" -subnet-file="$work/$node.json" "$@"
}

start_agent() {
    local node=$1
    shift
    if [[ -e $work/agent-$node.log ]]; then mv -- "$work/agent-$node.log" "$work/agent-$node.previous.log"; fi
    # exec keeps the tracked PID equal to the Agent's, not a wrapper waiting on it.
    (exec_agent "$node" "$@") >>"$work/agent-$node.log" 2>&1 &
    local pid=$!
    agent_pids[$node]=$pid
    register_pid "$pid"
    wait_until 15 "Agent $node 发布 subnet.json" agent_ready "$node" "$pid"
    local prefix=172.24.0
    [[ $node != b ]] || prefix=172.24.1
    ip -n "${!node}" -j -d -4 addr show dev xnet | jq -e --arg addr "$prefix.1" '
        .[0] | .linkinfo.info_kind == "ipvlan" and .linkinfo.info_data.mode == "l3s" and
        any(.addr_info[]; .local == $addr and .prefixlen == 24)' >/dev/null
    ip -n "${!node}" -j route show exact "$prefix.0/24" | jq -e --arg addr "$prefix.1" '
        any(.[]; .dev == "xnet" and .scope == "link" and .prefsrc == $addr)' >/dev/null
    assert_nat "${!node}"
    local direction filters
    for direction in ingress egress; do
        filters=$(ip netns exec "${!node}" tc filter show dev lab-parent "$direction")
        [[ -z $filters ]] || fail '不应安装 TC 重定向'
    done
}

assert_nat() {
    ip netns exec "$1" nft -j list table ip xnet_nat |
        jq -e -L "$repo/test/lib" 'include "nat"; xnet_nat_ok' >/dev/null
}

nat_packets() {
    ip netns exec "$1" nft -j list table ip xnet_nat |
        jq -er -L "$repo/test/lib" 'include "nat"; xnet_nat_packets | select(length == 2) | @tsv'
}

add_foreign_table() {
    ip netns exec "$1" nft -f - <<'NFT'
add table ip xnet_test_foreign
add chain ip xnet_test_foreign postrouting { type nat hook postrouting priority 120; policy accept; }
add rule ip xnet_test_foreign postrouting ip daddr 198.51.100.77 counter masquerade comment "foreign-rule"
NFT
}

table_shape() {
    ip netns exec "$1" nft -j -s list table "$2" "$3" | jq -S 'del(.. | objects | .handle, .packets, .bytes)'
}

setup_datapath() {
    require_cni
    setup_topology
    start_agent a -network-policy=false
    start_agent b -network-policy=false
    assert_policy_disabled a
    assert_policy_disabled b
}

assert_policy_disabled() {
    local node=$1
    jq -e 'has("policyDir") | not' "$work/$node.json" >/dev/null
    [[ ! -e $work/$node.json.policy ]] || fail "节点 $node 残留策略目录"
    assert_no_table "${!node}" inet xnet_policy
}

assert_agent_resources_removed() {
    local node=$1
    [[ ! -e $work/$node.json ]] || fail 'Agent 退出后残留 subnet.json'
    if ip -n "${!node}" link show dev xnet >/dev/null 2>&1; then fail 'Agent 退出后残留 xnet 接口'; fi
    assert_no_table "${!node}" ip xnet_nat
}

assert_peer_route_retained() {
    local node=$1
    case $node in
        a) route_present "$a" 172.24.1.0/24 192.0.2.102 ;;
        b) route_present "$b" 172.24.0.0/24 192.0.2.101 ;;
    esac
}

clean_and_assert_host_gw_removed() {
    local ns=$1
    for _ in 1 2; do
        timeout 10 ip netns exec "$ns" "$bin_dir/xnetd" cleanup-routes
        ip -n "$ns" -j -4 route show table main proto 200 | jq -e 'all(.[]; .dst == "default")' >/dev/null
        ip -n "$ns" -4 route show table main default | grep -F "default via $external_host dev lab-parent"
    done
    printf '%s: cleanup-routes 执行两次，非默认受管路由已清除\n' "$ns"
}

stop_agents_and_cleanup_routes() {
    local node
    stop_process "${agent_pids[a]}"
    stop_process "${agent_pids[b]}"
    for node in a b; do
        assert_agent_resources_removed "$node"
        assert_peer_route_retained "$node"
        clean_and_assert_host_gw_removed "${!node}"
    done
}

route_present() {
    ip -n "$1" -j -4 -N route show table main exact "$2" |
        jq -er --arg dst "$2" --arg via "$3" '
            [.[] | select((.protocol | tostring) == "200")] | select(length == 1) | .[0] |
            select(.dst == $dst and .gateway == $via and .dev == "lab-parent" and (.metric // 0) == 0) |
            "\(.dst) via \(.gateway) dev \(.dev) proto \(.protocol)"'
}

no_owned_route() {
    local routes
    routes=$(ip -n "$1" -4 route show table main proto 200 exact "$2") && [[ -z $routes ]]
}

service_dnat() {
    # dstnat is -100; older nft rejects the symbolic priority on OUTPUT.
    ip netns exec "$a" nft -f - <<NFT
add table ip xnet_test_service
add chain ip xnet_test_service output { type nat hook output priority -100; policy accept; }
add rule ip xnet_test_service output ip daddr $local_service tcp dport 8080 dnat to $local_backend:8081
add rule ip xnet_test_service output ip daddr $remote_service tcp dport 8080 dnat to $remote_backend:8081
NFT
}

clear_service_dnat() { ip netns exec "$a" nft delete table ip xnet_test_service; }

# One fresh TCP connection checks the listener, peer address, and exact NAT deltas.
check_nat_flow() {
    local from=$1 dst=$2 port=$3 server=$4 peer=$5 want_egress=$6 want_local=$7 bind=${8:-}
    local before after egress hairpin next_egress next_hairpin src_node=$a
    [[ $from != "$pb" ]] || src_node=$b
    before=$(nat_packets "$src_node")
    IFS=$'\t' read -r egress hairpin <<<"$before"
    ip netns exec "$from" python3 - "$dst" "$port" "$server $peer" "$bind" <<'PY'
import socket, sys
ip, port, expected, bind = sys.argv[1:]
with socket.create_connection((ip, int(port)), timeout=2, source_address=(bind, 0) if bind else None) as conn:
    with conn.makefile() as stream:
        reply = stream.readline().strip()
    if reply != expected:
        sys.exit(f"{ip}:{port}: expected {expected!r}, got {reply!r}")
PY
    after=$(nat_packets "$src_node")
    IFS=$'\t' read -r next_egress next_hairpin <<<"$after"
    (( next_egress - egress == want_egress && next_hairpin - hairpin == want_local )) ||
        fail "$dst:$port NAT 计数应增加 ($want_egress,$want_local)，实际 $before → $after"
    printf '  %s:%s → %s，服务端看到 %s；XNet SNAT 增量 (%s,%s)\n' "$dst" "$port" "$server" "$peer" "$want_egress" "$want_local"
}

listen_tcp() {
    local ns=$1
    ip netns exec "$ns" python3 -u - "$ns" >>"$work/$ns.log" 2>&1 <<'PY' &
import socket, sys
with socket.create_server(("0.0.0.0", 8081)) as server:
    print("ready:8081", flush=True)
    while True:
        conn, peer = server.accept()
        with conn:
            print(peer[0], flush=True)
            try:
                conn.sendall(f"{sys.argv[1]} {peer[0]}\n".encode())
            except OSError:
                pass  # Hook/policy probes may close immediately after connect.
PY
    register_pid "$!"
    wait_until 10 "$ns TCP 监听端口 8081" grep -x 'ready:8081' "$work/$ns.log"
}

check_ping() { ip netns exec "$1" ping -q -c 1 -W 2 "$2" >/dev/null || fail "$1 无法访问 $2"; }

# TCP probes distinguish a silent policy drop from refused/broken connections.
dial() { dial_from "$pa" "$@"; }
dial_from() {
    local from=$1
    shift
    ip netns exec "$from" python3 - "$@" <<'PY'
import socket, sys
ip, port, expected = sys.argv[1:]
try:
    with socket.create_connection((ip, int(port)), timeout=1):
        actual = "allow"
except TimeoutError:
    actual = "drop"
if actual != expected:
    sys.exit(f"{ip}:{port}: expected {expected}, got {actual}")
PY
}
