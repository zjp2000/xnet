#!/usr/bin/env bash
set -euo pipefail
repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd)
cd -- "$repo/test/e2e"
source ./lib.sh
source ./connectivity.sh
source ./service.sh
source ./policy.sh
source ./lifecycle.sh

: "${K8S_CONTEXT:?请显式设置专用测试集群 K8S_CONTEXT}"
NAMESPACE=${NAMESPACE:-kube-system}
suite=${SUITE:-default}
case $suite in
    default|connectivity|service|policy) ;;
    lifecycle) [[ ${ALLOW_DISRUPTIVE:-0} == 1 ]] || fail 'lifecycle 需要 ALLOW_DISRUPTIVE=1，将重启测试节点上的 Agent' ;;
    *) fail "未知套件：$suite" ;;
esac
for tool in kubectl jq; do command -v "$tool" >/dev/null || fail "缺少命令 $tool"; done
kubectl config get-contexts -o name -- "$K8S_CONTEXT" | grep -Fx -- "$K8S_CONTEXT" >/dev/null || fail "找不到 Context：$K8S_CONTEXT"
k get --raw=/readyz >/dev/null
proxy_config=$(k -n kube-system get configmap kube-proxy -o json | jq -er '.data["config.conf"]')
proxy_mode=$(awk '$1 == "mode:" {gsub(/["\047]/, "", $2); print $2}' <<<"$proxy_config")
case $proxy_mode in
    ''|iptables) ;; # kube-proxy defaults to iptables on Linux
    *) fail "需要 kube-proxy iptables 模式，实际为 $proxy_mode" ;;
esac
E2E_SERVER_IMAGE=${E2E_SERVER_IMAGE:-docker.io/library/busybox:1.37.0}
E2E_CLIENT_IMAGE=${E2E_CLIENT_IMAGE:-docker.io/curlimages/curl:8.12.1}
run_id=$(< /proc/sys/kernel/random/uuid)
run_id=${run_id:0:12}
test_ns=xnet-e2e-$run_id
peer_ns=$test_ns-peer
work=$(mktemp -d -t xnet-e2e.XXXXXXXX)
created_namespaces=()
workers=()
ds_uid=
test_labels=$(labels)

collect() {
    local dest ns node pod
    dest=$repo/artifacts/e2e/$(date -u +%Y%m%dT%H%M%S)-$run_id
    mkdir -p -- "$dest" || return
    cp -- "$work/"*.log "$dest/" 2>/dev/null
    for ns in "${created_namespaces[@]}"; do
        # Admission may inject credentials as environment variables; never archive those fields.
        k -n "$ns" get pods -o json | jq 'del(.items[].metadata.annotations) |
            .items[].spec |= del(.containers[].env, .containers[].envFrom,
                .initContainers[]?.env, .initContainers[]?.envFrom,
                .ephemeralContainers[]?.env, .ephemeralContainers[]?.envFrom)' >"$dest/$ns-pods.json" 2>&1
        k -n "$ns" get svc,endpointslice,networkpolicy -o yaml >"$dest/$ns-network.yaml" 2>&1
        k -n "$ns" get events -o yaml >"$dest/$ns-events.yaml" 2>&1
        k -n "$ns" logs -l "xnet.io/test-run=$run_id" --prefix --tail=200 >"$dest/$ns-pods.log" 2>&1
    done
    k -n "$NAMESPACE" get ds kube-xnet-ds -o json | jq '.status' >"$dest/daemonset.json"
    for node in "${workers[@]}"; do
        k get node "$node" -o json | jq '{name:.metadata.name, spec:{podCIDR:.spec.podCIDR},
            conditions:.status.conditions, addresses:.status.addresses}' >"$dest/node-$node.json"
        while read -r pod; do
            k -n "$NAMESPACE" logs "$pod" -c kube-xnet --tail=200 >"$dest/$pod.log" 2>&1
            k -n "$NAMESPACE" logs "$pod" -c kube-xnet --previous --tail=200 >"$dest/$pod-previous.log" 2>&1
        done < <(k -n "$NAMESPACE" get pods -l app=xnet --field-selector "spec.nodeName=$node" -o json |
            jq -r --arg uid "$ds_uid" '.items[] | select(any(.metadata.ownerReferences[]?; .uid == $uid)) | .metadata.name')
    done
    printf '诊断目录：%s\n' "$dest" >&2
}

finish() {
    local rc=$? ns
    trap - EXIT
    trap '' INT TERM HUP
    set +e
    if (( rc != 0 )); then collect; fi
    for ns in "${created_namespaces[@]}"; do
        if ! kubectl --context="$K8S_CONTEXT" delete namespace "$ns" --ignore-not-found --wait --timeout=90s; then
            printf '测试 Namespace 清理失败：%s（Context %s）\n' "$ns" "$K8S_CONTEXT" >&2
            if (( rc == 0 )); then rc=1; fi
        fi
    done
    if ! rm -rf -- "$work" && (( rc == 0 )); then rc=1; fi
    if (( rc == 0 )); then printf 'PASS: Kubernetes E2E (%s)\n' "$suite"; fi
    exit "$rc"
}
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM HUP
exec > >(tee "$work/run.log") 2>&1

ds=$(k -n "$NAMESPACE" get daemonset kube-xnet-ds -o json)
ds_uid=$(jq -er '.metadata.uid' <<<"$ds")
jq -e '.spec.template.spec.containers[] | select(.name == "kube-xnet") | .args | index("-network-policy=true") != null' \
    <<<"$ds" >/dev/null || fail 'DaemonSet 未启用 NetworkPolicy'

nodes=$(k get nodes -o json | jq -c '[.items[] | select(.metadata.labels["kubernetes.io/os"] == "linux" and
    (.metadata.labels | has("node-role.kubernetes.io/control-plane") | not) and .spec.unschedulable != true and
    (.spec.podCIDR // "" | contains(".")) and
    (any(.spec.taints[]?; .effect == "NoSchedule" or .effect == "NoExecute") | not) and
    any(.status.conditions[]?; .type == "Ready" and .status == "True"))]')
while read -r node; do
    if agent=$(agent_on "$node"); then
        agent_pod=$(jq -er '.metadata.name' <<<"$agent")
        jq -e '.spec.containers[] | select(.name == "kube-xnet") | .args | index("-network-policy=true") != null' \
            <<<"$agent" >/dev/null || fail "$node 上实际运行的 Agent 未开启策略"
        k -n "$NAMESPACE" exec "$agent_pod" -c kube-xnet -- cat /run/xnet/subnet.json |
            jq -e '.policyDir == "/run/xnet/subnet.json.policy"' >/dev/null || fail "$node 上未发布策略配置"
        k -n "$NAMESPACE" exec "$agent_pod" -c kube-xnet -- sh -ec \
            'test -d /run/xnet/subnet.json.policy && nft list table inet xnet_policy >/dev/null' ||
            fail "$node 上的 Agent 未实际安装规则"
        workers+=("$node")
    fi
    if (( ${#workers[@]} == 2 )); then break; fi
done < <(jq -r '.[].metadata.name' <<<"$nodes")
(( ${#workers[@]} == 2 )) || fail '需要两个可调度 Linux Worker（IPv4 NodeCIDR、Ready XNet Agent）'
node_a=${workers[0]}; node_b=${workers[1]}
printf 'Context=%s, Worker=%s,%s, 测试 Namespace=%s\n' "$K8S_CONTEXT" "$node_a" "$node_b" "$test_ns"
create_namespace "$test_ns"
create_pod "$test_ns" server-a "$node_a" server server
create_pod "$test_ns" server-b "$node_b" server server
create_pod "$test_ns" client-a "$node_a" client client
create_pod "$test_ns" client-b "$node_b" client client
server_a=$(pod_ip "$test_ns" server-a)
server_b=$(pod_ip "$test_ns" server-b)
a_url=http://$server_a:8081/id
b_url=http://$server_b:8081/id

case $suite in
    default) connectivity; service; policy ;;
    connectivity) connectivity ;;
    service) service ;;
    policy) policy ;;
    lifecycle) lifecycle ;;
esac
