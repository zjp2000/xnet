#!/usr/bin/env bash
set -euo pipefail

replacement_agent() {
    local current
    current=$(agent_on "$1") && jq -e --arg uid "$2" '.metadata.uid != $uid' <<<"$current"
}

coredns_gone() {
    k -n kube-system get pods -l k8s-app=kube-dns -o json | jq -e '.items | length == 0'
}

node_routes() {
    timeout -k 1s 5s docker exec "${node_ids[$1]}" ip -j -4 -N route show table main "${@:2}"
}

host_gw_present() {
    local node=$1 peer=$2
    node_routes "$node" exact "${pod_cidrs[$peer]}" |
        jq -ec --arg dst "${pod_cidrs[$peer]}" --arg via "${gateways[$peer]}" --arg dev "${parents[$node]}" '
            [.[] | select((.protocol | tostring) == "200")] | select(length == 1) | .[0] |
            select(.dst == $dst and .gateway == $via and .dev == $dev and (.metric // 0) == 0 and
                   (.type // "unicast") == "unicast" and (.scope // "global") == "global" and (has("nexthops") | not))'
}

agents_gone() {
    k -n "$NAMESPACE" get pods -l app=xnet -o json | jq -e '.items | length == 0'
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
        routes=$(ip -4 route show table main proto 200)
        test -z "$routes"'
}

uninstall_xnet() {
    local node peer id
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
    await 30 'Helm 卸载后所有 Agent 停止' agents_gone
    for node in "${nodes[@]}"; do
        for peer in "${nodes[@]}"; do
            [[ $peer != "$node" ]] || continue
            printf '[E2E] Agent 停止后 %s → %s: ' "$node" "$peer"
            host_gw_present "$node" "$peer"
        done
    done
    [[ $(timeout 10s docker image inspect --format '{{.Id}}' "$e2e_image") == "$image_id" ]] ||
        fail '逐节点清理需要本次构建的本地镜像'
    for node in "${nodes[@]}"; do
        id=${node_ids[$node]}
        [[ $(timeout 10s docker inspect --format '{{index .Config.Labels "io.x-k8s.kind.cluster"}}' "$id") == "$cluster_name" ]] ||
            fail "$id 不属于本次测试集群"
        for _ in 1 2; do
            run_timed 30s docker run --rm --pull=never --network "container:$id" --cap-drop ALL --cap-add NET_ADMIN \
                --entrypoint /bin/xnetd "$e2e_image" cleanup-routes
            node_routes "$node" proto 200 | jq -e 'length == 0' >/dev/null
        done
        printf '[E2E] %s: cleanup-routes 执行两次，主表受管路由已清除\n' "$node"
        await 30 "$node 卸载后 XNet NAT 消失，kube-proxy 表仍在" assert_node_uninstalled "$node"
        # Agent deliberately retains policy across restarts; safe to remove only after DEL and uninstall.
        node_nft "$node" delete table inet xnet_policy
        node_nft "$node" -j list tables | jq -e '
            any(.nftables[].table?; .family == "ip" and .name == "kube-proxy") and
            all(.nftables[].table?; .name != "xnet_policy" or .family != "inet")' >/dev/null
        printf '[E2E] %s: XNet tables removed, ip kube-proxy retained\n' "$node"
    done
}

# The watcher lives only in an owned kind node. Its stdin is a stop channel.
watch_host_gw() {
    local fifo=$work/watch-$node
    mkfifo "$fifo"
    exec {watch_fd}<>"$fifo"
    # shellcheck disable=SC2016
    timeout -k 2s 250s docker exec -i "${node_ids[$node]}" bash -ec '
        log=$(mktemp)
        stdbuf -oL ip -o -4 monitor route >"$log" &
        pid=$!
        finish_watch() {
            kill "$pid" 2>/dev/null || true
            wait "$pid" 2>/dev/null || true
            awk -v dst="$1" "\$1 == dst || (\$1 == \"Deleted\" && \$2 == dst)" "$log"
            rm -f -- "$log"
        }
        trap '\''finish_watch "$1"'\'' EXIT
        ready=false
        for _ in {1..80}; do
            for fd in /proc/"$pid"/fd/*; do
                link=$(readlink "$fd") || continue
                if [[ $link =~ ^socket:\[([0-9]+)\]$ ]] &&
                    awk -v inode="${BASH_REMATCH[1]}" "\$2 == 0 && \$4 != \"00000000\" && \$NF == inode {found=1} END {exit !found}" /proc/net/netlink; then
                    ready=true
                    break 2
                fi
            done
            sleep 0.1
        done
        "$ready"
        echo ready
        read -rt 230 stop
        kill -0 "$pid"
    ' -- "${pod_cidrs[$peer]}" <&"$watch_fd" >"$watch_log" 2>&1 &
    watch_pid=$!
    await 10 "$node 路由监听已订阅" grep -Fx ready "$watch_log"
}

stop_route_watch() {
    if [[ -n $watch_pid ]]; then
        printf 'stop\n' >&"$watch_fd"
        local rc=0
        wait "$watch_pid" || rc=$?
        watch_pid=''
        exec {watch_fd}>&-
        return "$rc"
    fi
}

restart_worker() (
    local node=$1 peer=$2 agent pod uid fresh watch_pid='' watch_fd
    local watch_log=$artifacts/xnet/before-restart/$node-route-events.log
    trap 'stop_route_watch' EXIT
    agent=$(agent_on "$node") || fail "$node 上没有唯一的 Ready XNet Pod"
    pod=$(jq -er '.metadata.name' <<<"$agent")
    uid=$(jq -er '.metadata.uid' <<<"$agent")
    printf '仅重启 Worker %s 的 Agent %s/%s\n' "$node" "$NAMESPACE" "$pod"
    save_agent_logs "$pod" "$artifacts/xnet/before-restart"
    host_gw_present "$node" "$peer" | tee "$artifacts/xnet/before-restart/$node-route.json"
    watch_host_gw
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
    host_gw_present "$node" "$peer" | tee "$artifacts/xnet/before-restart/$node-route-after.json"
    stop_route_watch
    if grep -qF "Deleted ${pod_cidrs[$peer]} " "$watch_log"; then fail "$node 重启期间删除了 Host-GW 路由"; fi
    printf '[E2E] %s: 重启监听未观察到删除 %s\n' "$node" "${pod_cidrs[$peer]}"
    expect_http "$test_ns" client-b "$b_url" server-b
)

lifecycle() {
    local node old_uid info route service_url=http://lifecycle-service:8080/id
    local -A pod_cidrs=() gateways=() parents=()
    for node in "${nodes[@]}"; do
        info=$(k get node "$node" -o json)
        pod_cidrs[$node]=$(jq -er '.spec.podCIDR' <<<"$info")
        gateways[$node]=$(jq -er '[.status.addresses[] | select(.type == "InternalIP" and (.address | contains(".") and (contains(":") | not))) | .address] | first' <<<"$info")
        parents[$node]=$(timeout -k 1s 5s docker exec "${node_ids[$node]}" cat /run/xnet/subnet.json | jq -er '.masterInterface')
    done
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b
    old_uid=$(k -n "$test_ns" get pod client-b -o json | jq -er '.metadata.uid')
    k -n "$test_ns" delete pod client-b --timeout=90s
    create_pod "$test_ns" client-b "$node_a" client client
    k -n "$test_ns" get pod client-b -o json | jq -e --arg uid "$old_uid" '.metadata.uid != $uid' >/dev/null
    expect_http "$test_ns" client-b "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b

    route=$(host_gw_present "$node_a" "$node_b")
    printf '[E2E] 删除并等待周期修复（不修改 Node）：%s\n' "$route"
    timeout -k 1s 5s docker exec "${node_ids[$node_a]}" ip -4 route del table main "${pod_cidrs[$node_b]}" \
        via "${gateways[$node_b]}" dev "${parents[$node_a]}" proto 200
    await 75 'Host-GW 路由周期修复' host_gw_present "$node_a" "$node_b"
    host_gw_present "$node_a" "$node_b"
    expect_http "$test_ns" client-b "$b_url" server-b

    create_service lifecycle-service '{"xnet.io/pod":"server-a"}'
    await 60 '重启用的 Service EndpointSlice' endpoints_are lifecycle-service '["server-a"]'
    expect_http "$test_ns" client-a "$service_url" server-a
    apply_policy "$test_ns" restart-guard '{"podSelector":{"matchLabels":{"role":"client"}},"policyTypes":["Egress"]}'
    expect_http "$test_ns" client-a "$a_url" drop
    expect_http "$test_ns" client-a "$b_url" drop
    apply_policy "$test_ns" restart-probe '{"podSelector":{"matchLabels":{"xnet.io/pod":"client-b"}},"policyTypes":["Egress"],
        "egress":[{"to":[{"podSelector":{"matchLabels":{"xnet.io/pod":"server-b"}}}],"ports":[{"protocol":"TCP","port":8081}]}]}'
    expect_http "$test_ns" client-b "$b_url" server-b
    restart_worker "$node_a" "$node_b"
    restart_worker "$node_b" "$node_a"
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
