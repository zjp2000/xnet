#!/usr/bin/env bash
# Two simulated Kubernetes nodes, real CNI/IPvLAN links and a minimal Node API.
set -euo pipefail
export LC_ALL=C
unset XNET_FILES_TO_COPY_ON_BOOT
export CNI_PATH=${CNI_PATH:-/opt/cni/bin}
fail() { printf 'ipvlan L3S 测试失败：%s\n' "$*" >&2; exit 1; }
[[ $# -le 1 ]] || fail '用法：netns-smoke.sh [--policy-hooks|--network-policy]'
case ${1:-} in
    '') ;;
    --policy-hooks|--network-policy) command -v nft >/dev/null || fail '缺少命令 nft' ;;
    *) fail '用法：netns-smoke.sh [--policy-hooks|--network-policy]' ;;
esac
(( EUID == 0 )) || fail '请在 Linux 测试虚拟机中以 root 运行'
for tool in ip iptables tc jq ping python3; do
    command -v "$tool" >/dev/null || fail "缺少命令 $tool"
done
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
[[ -x $repo/bin/xnet && -x $repo/bin/xnetd ]] || fail '请先运行 make build'
work=$(mktemp -d -t xnet-l3s.XXXXXX)
name=${work##*/}
a=$name-a; b=$name-b; ext=$name-ext
pa=$name-pa; pa2=$name-pa2; pb=$name-pb; late=$name-late
namespaces=(); pids=(); agents=()
export XTABLES_LOCKFILE="$work/xtables.lock"
cleanup() {
    local rc=$? pid ns remaining=0
    for pid in "${pids[@]}" "${agents[@]}"; do kill -TERM "$pid" 2>/dev/null || true; done
    for pid in "${pids[@]}" "${agents[@]}"; do wait "$pid" 2>/dev/null || true; done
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
pod_namespaces=("$pa" "$pa2" "$pb")
if [[ ${1:-} == --network-policy ]]; then pod_namespaces+=("$late"); fi
for ns in "$a" "$b" "$ext" "${pod_namespaces[@]}"; do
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

# Serve a static kubeadm ConfigMap and mock informer endpoints.
printf '{"rv":"1","items":[]}\n' > "$work/policies.json"
ip netns exec "$ext" python3 -u - "$work" "$pa" "$pa2" "$pb" "$late" >"$work/api.log" 2>&1 <<'PY' &
import json, sys, time
from pathlib import Path
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

work, pa, pa2, pb, late = sys.argv[1:]
nodes = [{"apiVersion": "v1", "kind": "Node", "metadata": {"name": n, "resourceVersion": "1"},
          "spec": {"podCIDR": f"172.24.{i}.0/24"},
          "status": {"addresses": [{"type": "InternalIP", "address": f"192.0.2.{101+i}"}]}}
         for i, n in enumerate(("a", "b"))]
pods = [{"apiVersion": "v1", "kind": "Pod",
         "metadata": {"name": name, "namespace": "lab", "uid": "uid-" + name,
                      "resourceVersion": "1", "labels": {"role": role}},
         "spec": {"nodeName": node, "containers": [{"name": "app", "ports": [{"name": "web", "containerPort": 8081}],
                  "securityContext": {"capabilities": {"drop": ["ALL"]}}}]},
         "status": {"podIP": ip, "phase": "Running"}}
        for name, node, ip, role in [(pa, "a", "172.24.0.2", "client"), (pa2, "a", "172.24.0.3", "server"),
                                      (pb, "b", "172.24.1.2", "server"), (late, "a", "172.24.0.4", "late")]]
pods.append({"apiVersion": "v1", "kind": "Pod", "metadata": {"name": pa + "-unsafe", "namespace": "lab",
              "uid": "uid-" + pa + "-unsafe", "resourceVersion": "1"},
             "spec": {"nodeName": "a", "containers": [{"name": "app"}]}})
ns = {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "lab", "resourceVersion": "1"}}
for kind, items in [("pods", pods), ("namespaces", [ns])]:
    (Path(work) / (kind + ".json")).write_text(json.dumps({"rv": "1", "items": items}))
resources = {"/api/v1/nodes": ("v1", "Node", nodes), "/api/v1/pods": ("v1", "Pod", "pods"),
             "/api/v1/namespaces": ("v1", "Namespace", "namespaces"),
             "/apis/networking.k8s.io/v1/networkpolicies": ("networking.k8s.io/v1", "NetworkPolicy", "policies")}

def load(source):
    if isinstance(source, list):
        return "1", source
    state = json.loads((Path(work) / (source + ".json")).read_text())
    return state["rv"], state["items"]

networking_version = {"groupVersion": "networking.k8s.io/v1", "version": "v1"}

class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        url = urlparse(self.path)
        if url.path == "/api":
            body = {"kind": "APIVersions", "versions": ["v1"]}
        elif url.path == "/apis":
            body = {"kind": "APIGroupList", "groups": [{"name": "networking.k8s.io",
                    "versions": [networking_version], "preferredVersion": networking_version}]}
        elif url.path in ("/api/v1", "/apis/networking.k8s.io/v1"):
            body = {"kind": "APIResourceList", "groupVersion": url.path.split("/", 2)[2],
                    "resources": [{"name": path.rsplit("/", 1)[1], "kind": kind,
                                   "namespaced": kind in ("Pod", "NetworkPolicy")}
                                  for path, (_, kind, _) in resources.items() if path.rsplit("/", 1)[0] == url.path]}
        elif url.path.endswith("/kubeadm-config"):
            body = {"apiVersion": "v1", "kind": "ConfigMap", "data": {"ClusterConfiguration":
                    "networking:\n  podSubnet: 172.24.0.0/21\n  serviceSubnet: 172.23.0.0/24\n"}}
        elif url.path in resources:
            api, kind, source = resources[url.path]
            rv, items = load(source)
            query = parse_qs(url.query)
            if query.get("watch") == ["true"]:
                self.send_response(200); self.send_header("Content-Type", "application/json"); self.end_headers()
                def send(event, obj):
                    self.wfile.write((json.dumps({"type": event, "object": obj}) + "\n").encode())
                    self.wfile.flush()
                if query.get("sendInitialEvents") == ["true"]:
                    for obj in items:
                        send("ADDED", obj)
                    send("BOOKMARK", {"apiVersion": api, "kind": kind, "metadata": {"resourceVersion": rv,
                                       "annotations": {"k8s.io/initial-events-end": "true"}}})
                if isinstance(source, list):
                    time.sleep(30)
                    return
                old = {obj["metadata"]["name"]: obj for obj in items}
                try:
                    while True:
                        time.sleep(0.1)
                        current, items = load(source)
                        if current == rv:
                            continue
                        new = {obj["metadata"]["name"]: obj for obj in items}
                        for name in old.keys() - new.keys():
                            obj = old[name]; obj["metadata"]["resourceVersion"] = current
                            send("DELETED", obj)
                        for name, obj in new.items():
                            if old.get(name) != obj:
                                send("MODIFIED" if name in old else "ADDED", obj)
                        rv, old = current, new
                except (BrokenPipeError, ConnectionResetError):
                    pass
                return
            body = {"apiVersion": api, "kind": kind + "List", "metadata": {"resourceVersion": rv}, "items": items}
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
policy_args=()
if [[ ${1:-} == --network-policy ]]; then policy_args=(-network-policy); fi
for node in a b; do
    ip netns exec "${!node}" env NODE_NAME="$node" "$repo/bin/xnetd" \
        -master-interface=lab-parent "${policy_args[@]}" \
        -kubeconfig-file="$work/kubeconfig" -subnet-file="$work/$node.json" >"$work/$node.log" 2>&1 &
    agents+=("$!")
done
for ((i=0; i<100; i++)); do
    [[ -s $work/a.json && -s $work/b.json ]] && break
    sleep 0.1
done
(( i < 100 )) || fail '等待 xnetd 发布配置超时'
for node in a b; do
    jq -e '.masterInterface == "lab-parent" and .podCIDR == "172.24.0.0/21" and
        .serviceCIDR == "172.23.0.0/24" and (has("Master") | not)' "$work/$node.json" >/dev/null
    ip -n "${!node}" -j -d link show dev xnet | jq -e '
        .[0].linkinfo | .info_kind == "ipvlan" and .info_data.mode == "l3s"' >/dev/null
    for direction in ingress egress; do
        [[ -z $(ip netns exec "${!node}" tc filter show dev lab-parent "$direction") ]] || fail '不应安装 TC 重定向'
    done
    if ip netns exec "${!node}" iptables -t nat -S XNET-PREROUTING >/dev/null 2>&1; then
        fail '不应创建旧 PREROUTING 链'
    fi
done
ip -n "$a" route show proto 200 | grep -Fq '172.24.1.0/24 via 192.0.2.102 dev lab-parent'
ip -n "$b" route show proto 200 | grep -Fq '172.24.0.0/24 via 192.0.2.101 dev lab-parent'

cni() {
    local command=$1 node=$2 pod=$3 identity=${4:-$3}
    jq -n --arg name "$name" --arg file "$work/$node.json" --arg dir "$work/cache" \
        '{cniVersion:"1.0.0",name:$name,type:"xnet",subnetFile:$file,dataDir:$dir}' |
        ip netns exec "${!node}" env CNI_COMMAND="$command" CNI_CONTAINERID="$pod" \
            CNI_ARGS="IgnoreUnknown=1;K8S_POD_NAMESPACE=lab;K8S_POD_NAME=$identity;K8S_POD_UID=uid-$identity" \
            CNI_NETNS="/var/run/netns/$pod" CNI_IFNAME=eth0 "$repo/bin/xnet"
}
add_pod() {
    local node=$1 pod=$2 address=$3 result
    result=$(cni ADD "$node" "$pod") || fail "ADD $pod：$result"
    jq -e --arg addr "$address/24" '
        .ips[0].address == $addr and (.ips[0].gateway == null) and
        any(.routes[]; .dst == "0.0.0.0/0" and .gw == null and .scope == 253)' <<<"$result" >/dev/null
    ip -n "$pod" -j -d -4 addr show dev eth0 | jq -e --arg addr "$address" '
        .[0] | .linkinfo.info_kind == "ipvlan" and .linkinfo.info_data.mode == "l3s" and
        any(.addr_info[]; .local == $addr and .prefixlen == 24)' >/dev/null
    ip -n "$pod" -j route show default | jq -e '
        length == 1 and .[0].dev == "eth0" and .[0].gateway == null and .[0].scope == "link"' >/dev/null
    [[ -z $(ip -n "$pod" -4 neigh show dev eth0 nud permanent) ]] || fail '不应创建永久邻居项'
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
check_ping "$pa" 192.0.2.1 # External namespace has no Pod return route.
# Simulate kube-proxy OUTPUT DNAT (not a full Kubernetes Service test).
ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.10 -p icmp -j DNAT --to-destination 172.24.0.3
ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.11 -p icmp -j DNAT --to-destination 172.24.1.2
check_ping "$pa" 172.23.0.10
check_ping "$pa" 172.23.0.11

if [[ -n ${1:-} ]]; then
    # Use fresh TCP connections; a positive check distinguishes policy drops
    # from a broken listener or route.
    for pod in "$pa2" "$pb"; do
        ip netns exec "$pod" python3 -u - >"$work/$pod.log" 2>&1 <<'PY' &
import socket

with socket.create_server(("0.0.0.0", 8081)) as server:
    print("ready", flush=True)
    while True:
        conn, _ = server.accept()
        conn.close()
PY
        pids+=("$!")
        for ((i=0; i<100; i++)); do
            grep -qx ready "$work/$pod.log" && break
            sleep 0.05
        done
        (( i < 100 )) || fail "等待 $pod 的 TCP 监听器就绪超时"
    done
    ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.10 -p tcp --dport 8080 -j DNAT --to-destination 172.24.0.3:8081
    ip netns exec "$a" iptables -t nat -A OUTPUT -d 172.23.0.11 -p tcp --dport 8080 -j DNAT --to-destination 172.24.1.2:8081

    dial() {
        ip netns exec "$pa" python3 - "$@" <<'PY'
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
fi

if [[ ${1:-} == --network-policy ]]; then
    update_policies() {
        jq -c --arg rv "$1" '{rv:$rv,items: map({apiVersion:"networking.k8s.io/v1",kind:"NetworkPolicy",
            metadata:{name:.name, namespace:"lab", resourceVersion:$rv}, spec:.spec})}' > "$work/policies.new"
        mv "$work/policies.new" "$work/policies.json"
    }
    wait_dial() {
        local i
        for ((i=0; i<30; i++)); do
            dial "$@" 2>"$work/dial.log" && return
            sleep 0.2
        done
        fail "策略未收敛：$*"
    }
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
    for ((i=0; i<160; i++)); do
        if ip netns exec "$b" nft list chain inet xnet_policy host_in >/dev/null 2>&1 &&
            ip netns exec "$pa" nft -s list chain inet xnet_policy outgoing | grep -q 'counter drop'; then
            break
        fi
        sleep 0.25
    done
    (( i < 160 )) || fail '无 API 事件时未修复 nftables 规则漂移'
    check_paths drop
    update_policies 10 <<<'[]'
    check_paths allow
    printf '通过：NetworkPolicy 默认拒绝、允许规则叠加、连接回包、链和成员增量更新、漂移修复和删除恢复\n'
fi

if [[ ${1:-} == --policy-hooks ]]; then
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
        local ns=$1 hook=$2 match=$3 dst=$4 port=$5
        dial "$dst" "$port" allow || fail "安装规则前 $dst:$port 不通"
        add_probe "$ns" "$hook" "$match"
        dial "$dst" "$port" drop || fail "$ns/$hook 未阻断 $dst:$port"
        ip netns exec "$ns" nft -j list chain ip xnet_policy_probe "$hook" |
            jq -e 'any(.nftables[].rule?.expr[]?; (.counter.packets // 0) > 0)' >/dev/null ||
            fail "$ns/$hook 的阻断规则计数为零"
        delete_probe "$ns"
        dial "$dst" "$port" allow || fail "撤销规则后 $dst:$port 不通"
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
    printf '通过：IPvLAN L3S 的 nftables 策略挂点验证\n'
fi

cni DEL a "$pa"
cni DEL a "$pa2"
cni DEL b "$pb"
cni DEL a "$pa" # Repeated DEL must succeed without a cache.
for pod in "$pa" "$pa2" "$pb"; do
    if ip -n "$pod" link show dev eth0 >/dev/null 2>&1; then fail 'DEL 后残留 Pod eth0'; fi
done
if [[ ${1:-} == --network-policy ]]; then
    if cni ADD a "$pa" "$pa-unsafe" >"$work/capabilities.log" 2>&1; then
        fail '未 drop ALL 的 Pod 不应通过 ADD'
    fi
    grep -Fq 'drop ALL capabilities' "$work/capabilities.log"
    if ip -n "$pa" link show dev eth0 >/dev/null 2>&1 || [[ -e $work/cache/$pa ]]; then
        fail '不安全 Pod 的 ADD 回滚后残留接口或缓存'
    fi
fi
# Force the L3 post-ADD default-route step to fail; the delegate must be rolled back.
ip -n "$pa" route add default dev lo
if cni ADD a "$pa" >"$work/rollback.log" 2>&1; then fail '默认路由冲突时 ADD 应失败'; fi
grep -Fq 'configure Pod default route' "$work/rollback.log"
if ip -n "$pa" link show dev eth0 >/dev/null 2>&1 || [[ -e $work/cache/$pa ]]; then fail 'ADD 回滚后残留接口或缓存'; fi
if compgen -G "/var/lib/cni/networks/$name/172.24.*" >/dev/null; then fail 'ADD/DEL 后残留 IPAM 地址'; fi
for pid in "${agents[@]}"; do kill -TERM "$pid"; wait "$pid"; done
agents=()
if [[ ${1:-} == --network-policy ]]; then
    # Keep host tables on stop (fail closed), but DEL must have removed all endpoint records.
    for node in a b; do
        ip netns exec "${!node}" nft list table inet xnet_policy >/dev/null
        [[ -z $(find "$work/$node.json.policy" -maxdepth 1 -type f -print) ]] || fail 'DEL 后残留 Endpoint 记录'
    done
fi
[[ -z $(ip -n "$a" route show proto 200) && -z $(ip -n "$b" route show proto 200) ]] || fail 'Agent 退出后残留 host-gw 路由'
for node in a b; do
    [[ ! -e $work/$node.json ]] || fail 'Agent 退出后残留 subnet.json'
    if ip -n "${!node}" link show dev xnet >/dev/null 2>&1; then fail 'Agent 退出后残留 xnet 接口'; fi
    rules=$(ip netns exec "${!node}" iptables -t nat -S)
    if grep -Eq 'XNET-(PRE|POST)ROUTING' <<< "$rules"; then fail 'Agent 退出后残留 XNet NAT 规则'; fi
done
printf '通过：IPvLAN L3S CNI、host-gw、外部访问、回滚和清理\n'
