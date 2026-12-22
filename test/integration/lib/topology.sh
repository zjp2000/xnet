#!/usr/bin/env bash
set -euo pipefail

setup_topology() {
    local node host ns
    declare -gA agent_pids=()
    a=$name-a; b=$name-b; ext=$name-ext
    pa=$name-pa; pa2=$name-pa2; pb=$name-pb; late=$name-late
    for ns in "$a" "$b" "$ext" "$pa" "$pa2" "$pb" "$late"; do new_ns "$ns"; done
    ip -n "$ext" link add br0 type bridge
    ip -n "$ext" addr add 192.0.2.1/24 dev br0
    ip -n "$ext" link set br0 up
    for node in a b; do
        ns=${!node}; host=101; [[ $node == b ]] && host=102
        ip -n "$ns" link add lab-parent type veth peer name "uplink-$node" netns "$ext"
        ip -n "$ns" addr add "192.0.2.$host/24" dev lab-parent
        ip -n "$ns" link set lab-parent up
        ip -n "$ns" route add default via 192.0.2.1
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
    wait_until 10 'Kubernetes API fixture' ip netns exec "$ext" python3 -c 'import socket; socket.create_connection(("192.0.2.1",8080),0.2).close()'
}

agent_ready() {
    local node=$1 pid=$2
    kill -0 "$pid" && grep -F 'Published subnet configuration' "$work/agent-$node.log" &&
        jq -e '.masterInterface == "lab-parent" and .podCIDR == "172.24.0.0/21" and
        .serviceCIDR == "172.23.0.0/24"' "$work/$node.json"
}

start_agent() {
    local node=$1
    shift
    if [[ -e $work/agent-$node.log ]]; then mv -- "$work/agent-$node.log" "$work/agent-$node.previous.log"; fi
    ip netns exec "${!node}" env NODE_NAME="$node" NO_PROXY=192.0.2.1 no_proxy=192.0.2.1 "$bin_dir/xnetd" \
        -master-interface=lab-parent "$@" \
        -kubeconfig-file="$work/kubeconfig" -subnet-file="$work/$node.json" >>"$work/agent-$node.log" 2>&1 &
    local pid=$!
    agent_pids[$node]=$pid
    register_pid "$pid"
    wait_until 15 "Agent $node 发布 subnet.json" agent_ready "$node" "$pid"
    ip -n "${!node}" -j -d link show dev xnet | jq -e '
        .[0].linkinfo | .info_kind == "ipvlan" and .info_data.mode == "l3s"' >/dev/null
    local direction
    for direction in ingress egress; do
        [[ -z $(ip netns exec "${!node}" tc filter show dev lab-parent "$direction") ]] || fail '不应安装 TC 重定向'
    done
    ip netns exec "${!node}" iptables -t nat -S PREROUTING | diff -u <(printf '%s\n' '-P PREROUTING ACCEPT') -
}

assert_policy_disabled() {
    local node=$1
    jq -e 'has("policyDir") | not' "$work/$node.json" >/dev/null
    [[ ! -e $work/$node.json.policy ]] || fail "节点 $node 残留策略目录"
    if ip netns exec "${!node}" nft list table inet xnet_policy >/dev/null 2>&1; then
        fail "节点 $node 禁用策略时不应创建规则"
    fi
}

assert_agent_clean() {
    local node=$1 rules
    [[ ! -e $work/$node.json ]] || fail 'Agent 退出后残留 subnet.json'
    [[ -z $(ip -n "${!node}" route show proto 200) ]] || fail 'Agent 退出后残留 Host-GW 路由'
    if ip -n "${!node}" link show dev xnet >/dev/null 2>&1; then fail 'Agent 退出后残留 xnet 接口'; fi
    rules=$(ip netns exec "${!node}" iptables -t nat -S)
    if grep -Fq XNET-POSTROUTING <<<"$rules"; then fail 'Agent 退出后残留 XNet NAT 规则'; fi
}

route_present() {
    ip -n "$1" route show proto 200 exact "$2" | grep -F "via $3 dev lab-parent"
}

no_owned_route() { [[ -z $(ip -n "$1" route show proto 200 exact "$2") ]]; }

service_dnat() {
    local protocol=$1
    local -a local_args=() remote_args=()
    if [[ $protocol == tcp ]]; then
        local_args=(--dport 8080 -j DNAT --to-destination 172.24.0.3:8081)
        remote_args=(--dport 8080 -j DNAT --to-destination 172.24.1.2:8081)
    else
        local_args=(-j DNAT --to-destination 172.24.0.3)
        remote_args=(-j DNAT --to-destination 172.24.1.2)
    fi
    ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.10 -p "$protocol" "${local_args[@]}"
    ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.11 -p "$protocol" "${remote_args[@]}"
}

listen_tcp() {
    local ns=$1 port=${2:-8081}
    ip netns exec "$ns" python3 -u - "$port" >>"$work/$ns.log" 2>&1 <<'PY' &
import socket, sys
with socket.create_server(("0.0.0.0", int(sys.argv[1]))) as server:
    print(f"ready:{sys.argv[1]}", flush=True)
    while True:
        conn, peer = server.accept()
        with conn:
            print(peer[0], flush=True)
PY
    listener_pid=$!
    register_pid "$listener_pid"
    wait_until 10 "$ns TCP 监听端口 $port" grep -x "ready:$port" "$work/$ns.log"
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
