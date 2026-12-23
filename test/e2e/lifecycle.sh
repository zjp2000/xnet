#!/usr/bin/env bash
set -euo pipefail

replacement_agent() {
    local current
    current=$(agent_on "$1") && jq -e --arg uid "$2" '.metadata.uid != $uid' <<<"$current"
}

coredns_gone() {
    k -n kube-system get pods -l k8s-app=kube-dns -o json | jq -e '.items | length == 0'
}

assert_node_uninstalled() {
    local node=$1
    node_nft "$node" -j list tables | jq -e '
        any(.nftables[].table?; .family == "ip" and .name == "kube-proxy") and
        all(.nftables[].table?; .family != "ip" or .name != "xnet_nat")' >/dev/null || return 1
    # shellcheck disable=SC2016
    timeout -k 1s 5s docker exec "${node_ids[$node]}" sh -ec '
        test ! -e /run/xnet/subnet.json
        test ! -e /etc/cni/net.d/10-xnet.conflist
        test ! -e /opt/cni/bin/xnet
        test -x /opt/cni/bin/ipvlan
        test -x /opt/cni/bin/host-local
        test -z "$(ip -o link show dev xnet 2>/dev/null || true)"
        routes=$(ip -4 route show proto 200)
        test -z "$routes"'
}

uninstall_xnet() {
    local node
    k cordon "${nodes[@]}"
    k delete namespace "$test_ns" "$peer_ns" --ignore-not-found --timeout=90s
    k -n kube-system scale deployment coredns --replicas=0
    await 90 'CoreDNS 停止并完成 CNI DEL' coredns_gone
    for node in "${nodes[@]}"; do
        # shellcheck disable=SC2016
        timeout -k 1s 5s docker exec "${node_ids[$node]}" sh -ec '
            for dir in /run/xnet/subnet.json.policy /var/lib/cni/xnet; do
                if test -d "$dir"; then
                    files=$(find "$dir" -maxdepth 1 -type f -print)
                    test -z "$files"
                fi
            done
            if test -d /var/lib/cni/networks/xnet-net; then
                leases=$(find /var/lib/cni/networks/xnet-net -maxdepth 1 -name "[0-9]*" -print)
                test -z "$leases"
            fi'
    done
    HELM_DRIVER=secret run_timed 130s helm uninstall xnet --wait --timeout 2m \
        --kubeconfig "$KUBECONFIG" --kube-context "$kind_context" --namespace "$NAMESPACE"
    for node in "${nodes[@]}"; do
        await 30 "$node 卸载后 XNet NAT 消失，kube-proxy 表仍在" assert_node_uninstalled "$node"
        # Agent deliberately retains policy across restarts; safe to remove only after DEL and uninstall.
        node_nft "$node" delete table inet xnet_policy
        node_nft "$node" -j list tables | jq -e '
            any(.nftables[].table?; .family == "ip" and .name == "kube-proxy") and
            all(.nftables[].table?; .name != "xnet_policy" or .family != "inet")' >/dev/null
        printf '[E2E] %s: XNet tables removed, ip kube-proxy retained\n' "$node"
    done
}

lifecycle() {
    local node agent pod uid fresh old_uid service_url=http://lifecycle-service:8080/id
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b
    old_uid=$(k -n "$test_ns" get pod client-b -o json | jq -er '.metadata.uid')
    k -n "$test_ns" delete pod client-b --timeout=90s
    create_pod "$test_ns" client-b "$node_a" client client
    k -n "$test_ns" get pod client-b -o json | jq -e --arg uid "$old_uid" '.metadata.uid != $uid' >/dev/null
    expect_http "$test_ns" client-b "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b

    create_service lifecycle-service '{"xnet.io/pod":"server-a"}'
    await 60 '重启用的 Service EndpointSlice' endpoints_are lifecycle-service '["server-a"]'
    expect_http "$test_ns" client-a "$service_url" server-a
    apply_policy "$test_ns" restart-guard '{"podSelector":{"matchLabels":{"role":"client"}},"policyTypes":["Egress"]}'
    expect_http "$test_ns" client-a "$a_url" drop
    expect_http "$test_ns" client-a "$b_url" drop
    for node in "$node_a" "$node_b"; do
        agent=$(agent_on "$node") || fail "$node 上没有唯一的 Ready XNet Pod"
        pod=$(jq -er '.metadata.name' <<<"$agent")
        uid=$(jq -er '.metadata.uid' <<<"$agent")
        printf '仅重启 Worker %s 的 Agent %s/%s\n' "$node" "$NAMESPACE" "$pod"
        save_agent_logs "$pod" "$artifacts/xnet/before-restart"
        # A UID precondition prevents accidentally deleting another Pod with the same name.
        jq -cn --arg uid "$uid" '{apiVersion:"v1",kind:"DeleteOptions",preconditions:{uid:$uid}}' |
            k delete --raw "/api/v1/namespaces/$NAMESPACE/pods/$pod" -f - >/dev/null
        # Sample same-node traffic during the restart; Integration tests additionally inspect the residual rules.
        request "$test_ns" client-a "$a_url" drop || fail '重启期间同节点受限流量未持续超时'
        await 150 "$node 上替换的 Agent Ready" replacement_agent "$node" "$uid"
        fresh=$(agent_on "$node" | jq -er '.metadata.name')
        printf '[E2E] Replacement Agent: %s\n' "$fresh"
        await 30 "$node Agent 发布配置及策略规则" verify_agent "$node"
        expect_http "$test_ns" client-a "$a_url" drop
        expect_http "$test_ns" client-a "$b_url" drop
    done
    clear_policies
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-a "$b_url" server-b
    expect_http "$test_ns" client-a "$service_url" server-a
    create_pod "$test_ns" client-new "$node_b" client client
    expect_http "$test_ns" client-new "$a_url" server-a
    expect_http "$test_ns" client-new "$b_url" server-b
    expect_http "$test_ns" client-new "$service_url" server-a
    uninstall_xnet
    printf 'PASS: lifecycle\n'
}
