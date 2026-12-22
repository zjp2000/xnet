#!/usr/bin/env bash
set -euo pipefail

replacement_agent() {
    local current
    current=$(agent_on "$1") && jq -e --arg uid "$2" '.metadata.uid != $uid' <<<"$current"
}

lifecycle() {
    local node agent pod uid fresh old_uid
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b
    old_uid=$(k -n "$test_ns" get pod client-b -o json | jq -er '.metadata.uid')
    k -n "$test_ns" delete pod client-b --timeout=90s
    create_pod "$test_ns" client-b "$node_a" client client
    k -n "$test_ns" get pod client-b -o json | jq -e --arg uid "$old_uid" '.metadata.uid != $uid' >/dev/null
    expect_http "$test_ns" client-b "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b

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
    create_pod "$test_ns" client-new "$node_b" client client
    expect_http "$test_ns" client-new "$a_url" server-a
    expect_http "$test_ns" client-new "$b_url" server-b
    printf 'PASS: lifecycle\n'
}
