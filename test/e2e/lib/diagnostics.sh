#!/usr/bin/env bash
set -euo pipefail

save_agent_logs() {
    local pod=$1 dest=$2 init
    mkdir -p "$dest" || return 1
    k -n "$NAMESPACE" logs "$pod" -c kube-xnet --tail=300 >"$dest/$pod.log" 2>&1 || true
    k -n "$NAMESPACE" logs "$pod" -c kube-xnet --previous --tail=300 >"$dest/$pod-previous.log" 2>&1 || true
    while read -r init; do
        [[ -n $init ]] || continue
        k -n "$NAMESPACE" logs "$pod" -c "$init" --tail=200 >"$dest/$pod-init-$init.log" 2>&1 || true
    done < <(k -n "$NAMESPACE" get pod "$pod" -o json | jq -r '.spec.initContainers[]?.name')
}

collect() {
    printf '[E2E] Collecting diagnostics\n'
    local ns id node pod mode
    mkdir -p "$artifacts/cluster" "$artifacts/nodes" "$artifacts/xnet" "$artifacts/tests" || return
    cp -- "$work/last-attempt.log" "$work/startup-probe.log" "$artifacts/tests/" 2>/dev/null || true
    { uname -r; timeout 10s docker version --format '{{.Server.Version}}'; timeout 10s "$kind" version; timeout 10s helm version --short; } >"$artifacts/versions.txt" 2>&1
    if [[ -s ${KUBECONFIG:-} ]]; then
        k version -o json >"$artifacts/cluster/version.json" 2>&1
        k get nodes -o json | jq '[.items[] | {name:.metadata.name, podCIDRs:.spec.podCIDRs, addresses:.status.addresses, conditions:.status.conditions, nodeInfo:.status.nodeInfo}]' >"$artifacts/cluster/nodes.json" 2>&1
        # Whitelist fields: never copy complete Pod specs, env, annotations or tokens.
        k get pods -A -o json | jq '[.items[] | {name:.metadata.name, namespace:.metadata.namespace, uid:.metadata.uid, node:.spec.nodeName,
            images:[.spec.containers[].image], status:{phase:.status.phase,podIP:.status.podIP,conditions:.status.conditions,
            containers:.status.containerStatuses, initContainers:.status.initContainerStatuses}}]' >"$artifacts/cluster/pods.json" 2>&1
        k get events -A -o json | jq '[.items[] | {namespace:.metadata.namespace, object:.involvedObject, reason, message, count, lastTimestamp}]' >"$artifacts/cluster/events.json" 2>&1
        k -n "$NAMESPACE" get ds kube-xnet-ds kube-proxy -o json | jq '[.items[] | {name:.metadata.name, uid:.metadata.uid, status}]' >"$artifacts/cluster/daemonsets.json" 2>&1
        { mode=$(proxy_mode) && printf 'mode=%s\n' "${mode:-<missing or empty>}"; } >"$artifacts/cluster/kube-proxy-mode.txt" 2>&1
        while IFS=$'\t' read -r node pod; do
            [[ -n $node && -n $pod ]] || continue
            mkdir -p "$artifacts/nodes/$node" || continue
            k -n kube-system logs "$pod" -c kube-proxy --tail=200 >"$artifacts/nodes/$node/kube-proxy.log" 2>&1 || true
        done < <(k -n kube-system get pods -l k8s-app=kube-proxy -o json |
            jq -r '.items[] | [.spec.nodeName, .metadata.name] | @tsv')
        k -n kube-system get deployment coredns -o json | jq '{name:.metadata.name, status}' >"$artifacts/cluster/coredns.json" 2>&1
        for ns in "$test_ns" "$peer_ns"; do
            k -n "$ns" get svc,endpointslice,networkpolicy -o json | jq '[.items[] | {kind, name:.metadata.name, labels:.metadata.labels, spec, endpoints, ports}]' >"$artifacts/tests/$ns-network.json" 2>&1
            k -n "$ns" logs -l "xnet.io/test-run=$run_id" --prefix --tail=200 >"$artifacts/tests/$ns-pods.log" 2>&1
        done
        while read -r pod; do
            [[ -n $pod ]] || continue
            save_agent_logs "$pod" "$artifacts/xnet"
        done < <(k -n "$NAMESPACE" get pods -l app=xnet -o json | jq -r '.items[].metadata.name')
    fi
    for id in "${owned_ids[@]}"; do
        node=$(timeout 10s docker inspect --format '{{.Name}}' "$id") || continue
        node=${node#/}
        mkdir -p "$artifacts/nodes/$node" || continue
        # The inspect/exec targets are recorded node IDs, not arbitrary host containers.
        timeout -k 2s 30s docker exec "$id" sh -c '
            ip -details link show; ip -4 addr show; ip -4 route show table all; ip rule show; ip neigh show
            nft -a list ruleset; sysctl net.ipv4.ip_forward
            ls -l /opt/cni/bin /etc/cni/net.d /run/xnet /run/netns /run/xnet/subnet.json.policy
            cat /etc/cni/net.d/10-xnet.conflist /run/xnet/subnet.json
            crictl info | jq .config.cni
            journalctl -u kubelet -u containerd --no-pager -n 200
        ' >"$artifacts/nodes/$node/network.log" 2>&1
        # shellcheck disable=SC2016
        timeout -k 2s 15s docker exec "$id" sh -c '
            for pair in "ip kube-proxy" "ip xnet_nat" "inet xnet_policy"; do
                echo "=== $pair ==="
                set -- $pair
                nft -a list table "$1" "$2"
            done
        ' >"$artifacts/nodes/$node/tables.log" 2>&1
        # The node's shell enumerates its own netns, not the runner's.
        # shellcheck disable=SC2016
        timeout -k 2s 20s docker exec "$id" sh -c '
            ip netns list
            for ns in $(ip netns list | cut -d" " -f1); do
                echo "=== $ns ==="; ip -n "$ns" -4 addr; ip -n "$ns" -4 route; ip netns exec "$ns" nft -a list ruleset
            done
        ' >"$artifacts/nodes/$node/pod-netns.log" 2>&1
    done
}
