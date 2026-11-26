#!/usr/bin/env bash
# Two simulated Kubernetes nodes, real CNI/IPvLAN links and a minimal Node API.
set -euo pipefail
export LC_ALL=C
unset XNET_FILES_TO_COPY_ON_BOOT
export CNI_PATH=${CNI_PATH:-/opt/cni/bin}
fail() { printf 'ipvlan L3 测试失败：%s\n' "$*" >&2; exit 1; }
mode=${1:-l3s}
[[ $mode == l3 || $mode == l3s ]] || fail '模式必须为 l3 或 l3s'
(( EUID == 0 )) || fail '请在 Linux 测试虚拟机中以 root 运行'
for tool in ip iptables jq ping python3; do
    command -v "$tool" >/dev/null || fail "缺少命令 $tool"
done
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
[[ -x $repo/bin/xnet && -x $repo/bin/xnetd ]] || fail '请先运行 make build'
work=$(mktemp -d -t xnet-l3s.XXXXXX)
name=${work##*/}
a=$name-a; b=$name-b; ext=$name-ext
pa=$name-pa; pa2=$name-pa2; pb=$name-pb
namespaces=(); pids=()
export XTABLES_LOCKFILE="$work/xtables.lock"
cleanup() {
    local rc=$? pid ns remaining=0
    for pid in "${pids[@]}"; do kill -TERM "$pid" 2>/dev/null || true; done
    for pid in "${pids[@]}"; do wait "$pid" 2>/dev/null || true; done
    for ns in "${namespaces[@]}"; do
        if ! ip netns del "$ns"; then remaining=1; rc=1; fi
    done
    if (( rc != 0 )); then tail -n 40 "$work"/*.log >&2 || true; fi
    # Only release test IPAM allocations once all test namespaces are removed.
    if (( remaining == 0 )); then rm -rf -- "/var/lib/cni/networks/$name"; fi
    rm -rf -- "$work"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
for ns in "$a" "$b" "$ext" "$pa" "$pa2" "$pb"; do
    ip netns add "$ns"
    namespaces+=("$ns")
    ip -n "$ns" link set lo up
done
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

# Serve a static kubeadm ConfigMap and NodeList, including watch-list initial events.
ip netns exec "$ext" python3 -u - >"$work/api.log" 2>&1 <<'PY' &
import json, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

nodes = [{"apiVersion": "v1", "kind": "Node", "metadata": {"name": n, "resourceVersion": "1"},
          "spec": {"podCIDR": f"172.24.{i}.0/24"},
          "status": {"addresses": [{"type": "InternalIP", "address": f"192.0.2.{101+i}"}]}}
         for i, n in enumerate(("a", "b"))]

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlparse(self.path)
        if url.path.endswith("/kubeadm-config"):
            body = {"apiVersion": "v1", "kind": "ConfigMap", "data": {"ClusterConfiguration":
                    "networking:\n  podSubnet: 172.24.0.0/21\n  serviceSubnet: 172.23.0.0/24\n"}}
        elif url.path == "/api/v1/nodes":
            query = parse_qs(url.query)
            if query.get("watch") == ["true"]:
                self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
                if query.get("sendInitialEvents") == ["true"]:
                    for node in nodes:
                        self.wfile.write((json.dumps({"type": "ADDED", "object": node}) + "\n").encode())
                    bookmark = {"apiVersion": "v1", "kind": "Node", "metadata": {"resourceVersion": "1",
                                "annotations": {"k8s.io/initial-events-end": "true"}}}
                    self.wfile.write((json.dumps({"type": "BOOKMARK", "object": bookmark}) + "\n").encode())
                self.wfile.flush()
                time.sleep(30)
                return
            body = {"apiVersion": "v1", "kind": "NodeList", "metadata": {"resourceVersion": "1"}, "items": nodes}
        else:
            self.send_error(404); return
        self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
        self.wfile.write(json.dumps(body).encode())

ThreadingHTTPServer(("192.0.2.1", 8080), Handler).serve_forever()
PY
pids+=("$!")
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
# The server is local to the isolated underlay; wait for it before starting agents.
for ((i=0; i<100; i++)); do
    if ip netns exec "$ext" python3 -c 'import socket; socket.create_connection(("192.0.2.1",8080),0.2).close()' 2>/dev/null; then break; fi
    sleep 0.1
done
(( i < 100 )) || fail '等待 Node API 超时'
for node in a b; do
    ip netns exec "${!node}" env NODE_NAME="$node" "$repo/bin/xnetd" \
        -stick-cni-master=lab-parent -stick-cni-type=ipvlan -stick-cni-mode="$mode" \
        -kubeconfig-file="$work/kubeconfig" -subnet-file="$work/$node.json" >"$work/$node.log" 2>&1 &
    pids+=("$!")
done
for ((i=0; i<100; i++)); do
    [[ -s $work/a.json && -s $work/b.json ]] && break
    sleep 0.1
done
(( i < 100 )) || fail '等待 xnetd 发布配置超时'
ip -n "$a" route show proto 200 | grep -Fq '172.24.1.0/24 via 192.0.2.102 dev lab-parent'
ip -n "$b" route show proto 200 | grep -Fq '172.24.0.0/24 via 192.0.2.101 dev lab-parent'

cni() {
    local command=$1 node=$2 pod=$3
    jq -n --arg name "$name" --arg file "$work/$node.json" --arg dir "$work/cache" \
        '{cniVersion:"1.0.0",name:$name,type:"xnet",subnetFile:$file,dataDir:$dir}' |
        ip netns exec "${!node}" env CNI_COMMAND="$command" CNI_CONTAINERID="$pod" \
            CNI_NETNS="/var/run/netns/$pod" CNI_IFNAME=eth0 "$repo/bin/xnet"
}
add_pod() {
    local node=$1 pod=$2 address=$3
    cni ADD "$node" "$pod" | jq -e --arg addr "$address/24" '
        .ips[0].address == $addr and (.ips[0].gateway == null) and
        any(.routes[]; .dst == "0.0.0.0/0" and .gw == null)' >/dev/null
    ip -n "$pod" -j route show default | jq -e 'length == 1 and .[0].dev == "eth0" and .[0].gateway == null' >/dev/null
}
add_pod a "$pa" 172.24.0.2
add_pod a "$pa2" 172.24.0.3
add_pod b "$pb" 172.24.1.2
check_ping() { ip netns exec "$1" ping -q -c 1 -W 2 "$2" >/dev/null || fail "$1 无法访问 $2"; }
check_ping "$a" 172.24.0.2
check_ping "$pa" 172.24.0.1
check_ping "$pa" 172.24.0.3
check_ping "$pa" 172.24.1.2
check_ping "$pb" 172.24.0.2
if [[ $mode == l3s ]]; then
    check_ping "$pa" 192.0.2.1 # External namespace has no Pod return route.
    # Simulate kube-proxy OUTPUT DNAT (not a full Kubernetes Service test).
    ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.10 -p icmp -j DNAT --to-destination 172.24.0.3
    ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.11 -p icmp -j DNAT --to-destination 172.24.1.2
    check_ping "$pa" 172.23.0.10
    check_ping "$pa" 172.23.0.11
else
    ip -n "$ext" route add 172.24.0.0/24 via 192.0.2.101
    check_ping "$pa" 192.0.2.1 # Plain L3 requires an upstream return route.
fi
cni DEL a "$pa"
cni DEL a "$pa2"
cni DEL b "$pb"
for pod in "$pa" "$pa2" "$pb"; do
    if ip -n "$pod" link show dev eth0 >/dev/null 2>&1; then fail 'DEL 后残留 Pod eth0'; fi
done
# Force the L3 post-ADD default-route step to fail; the delegate must be rolled back.
ip -n "$pa" route add default dev lo
if cni ADD a "$pa" >"$work/rollback.log" 2>&1; then fail '默认路由冲突时 ADD 应失败'; fi
grep -Fq 'configure ipvlan L3 default route' "$work/rollback.log"
if ip -n "$pa" link show dev eth0 >/dev/null 2>&1 || [[ -e $work/cache/$pa ]]; then fail 'ADD 回滚后残留接口或缓存'; fi
if compgen -G "/var/lib/cni/networks/$name/172.24.*" >/dev/null; then fail 'ADD/DEL 后残留 IPAM 地址'; fi
for pid in "${pids[@]:1}"; do kill -TERM "$pid"; wait "$pid"; done
pids=("${pids[0]}")
[[ -z $(ip -n "$a" route show proto 200) && -z $(ip -n "$b" route show proto 200) ]] || fail 'Agent 退出后残留 host-gw 路由'
printf '通过：IPvLAN %s CNI、host-gw、外部访问、回滚和清理\n' "$mode"
