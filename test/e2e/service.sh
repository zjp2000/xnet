#!/usr/bin/env bash
set -euo pipefail

mixed_backends() {
    # Each exec opens a new TCP connection. Track distinct backends across attempts.
    local response
    response=$(k -n "$test_ns" exec client-a -- curl --noproxy '*' -fsS --connect-timeout 1 --max-time 3 http://service-mixed:8080/id) || return 1
    case $response in
        server-a) seen_a=1 ;;
        server-b) seen_b=1 ;;
        *) printf '意外后端：%s\n' "$response" >&2; return 1 ;;
    esac
    (( seen_a && seen_b )) || { printf '已观察到后端 A=%s B=%s\n' "$seen_a" "$seen_b"; return 1; }
}

only_local_backend() {
    # shellcheck disable=SC2016
    k -n "$test_ns" exec client-a -- sh -ec '
        i=1
        while [ "$i" -le 8 ]; do
            rc=0
            response=$(curl --noproxy "*" -fsS --connect-timeout 1 --max-time 3 http://service-mixed:8080/id) || rc=$?
            if [ "$rc" -ne 0 ] || [ "$response" != server-a ]; then
                printf "本地后端检查 #%s: curl rc=%s, backend=%s\n" "$i" "$rc" "$response" >&2
                exit 1
            fi
            i=$((i+1))
        done'
}

local_nat_packets() {
    node_nft "$node_a" -j list table ip xnet_nat |
        jq -er -L "$repo/test/lib" 'include "nat"; xnet_nat_packets | .[1]'
}

local_service_snat() {
    local url=$1 xnet_ip=$2 before after
    before=$(local_nat_packets) || return 1
    request "$test_ns" client-a "$url" "$xnet_ip" || return 1
    after=$(local_nat_packets) || return 1
    (( after == before + 1 )) || { printf '本地 Service 新连接的 XNet 回流计数应增加 1 (%s → %s)\n' "$before" "$after" >&2; return 1; }
    printf '[E2E] Same-node different-Pod Service: peer=%s; XNet hairpin counter %s → %s\n' "$xnet_ip" "$before" "$after"
}

self_service_snat() {
    local ip=$1 xnet_ip=$2 before after peer flow
    before=$(local_nat_packets) || return 1
    peer=$(k -n "$test_ns" exec server-a -- wget -qO- -T 3 "http://$ip:8080/cgi-bin/ip") || return 1
    after=$(local_nat_packets) || return 1
    [[ $peer == "$xnet_ip" && $after == "$before" ]] ||
        { printf 'Pod 自访: peer=%s（预期 %s），XNet 回流计数 %s → %s\n' "$peer" "$xnet_ip" "$before" "$after" >&2; return 1; }
    flow=$(timeout -k 1s 5s docker exec "${node_ids[$node_a]}" conntrack -L -f ipv4 -p tcp \
        --orig-src "$server_a" --orig-dst "$ip" --dport 8080 2>"$work/self-conntrack.log") || return 1
    [[ $flow == *"src=$server_a dst=$xnet_ip sport=8081 "* ]] || { printf '自访 conntrack: %s\n' "$flow" >&2; return 1; }
    printf '[E2E] Pod self-Service: kube-proxy SNAT to %s; XNet counter unchanged (%s)\n%s\n' "$peer" "$after" "$flow"
}

service() {
    local seen_a=0 seen_b=0 service_ip xnet_ip proxy_hooks client_ip
    create_service service-local '{"xnet.io/pod":"server-a"}'
    create_service service-remote '{"xnet.io/pod":"server-b"}'
    create_service service-mixed '{"role":"server"}'
    await 60 '本地 Service EndpointSlice' endpoints_are service-local '["server-a"]'
    await 60 '远端 Service EndpointSlice' endpoints_are service-remote '["server-b"]'
    await 60 '混合 Service EndpointSlice' endpoints_are service-mixed '["server-a","server-b"]'
    expect_http "$test_ns" client-a http://service-local:8080/id server-a
    service_ip=$(k -n "$test_ns" get svc service-local -o jsonpath='{.spec.clusterIP}')
    xnet_ip=$(timeout -k 1s 5s docker exec "${node_ids[$node_a]}" ip -j -4 addr show dev xnet |
        jq -er '.[0].addr_info[0].local')
    await 30 '本地不同 Pod 的 Service 实际回流 SNAT' local_service_snat "http://$service_ip:8080/cgi-bin/ip" "$xnet_ip"
    cat "$work/last-attempt.log"
    proxy_hooks=$(node_nft "$node_a" -j list table ip kube-proxy | jq -ec '
        [.nftables[].chain? | select(.type == "nat" and (.hook == "output" or .hook == "postrouting")) | {hook, prio}] |
        select(any(.[]; .hook == "output") and any(.[]; .hook == "postrouting" and .prio < 110))')
    printf '[E2E] kube-proxy NAT hooks: %s; XNet postrouting priority: 110\n' "$proxy_hooks"
    await 30 'Pod 自访自身后端的 kube-proxy SNAT' self_service_snat "$service_ip" "$xnet_ip"
    cat "$work/last-attempt.log"
    expect_http "$test_ns" client-a http://service-remote:8080/id server-b
    client_ip=$(pod_ip "$test_ns" client-a)
    expect_http "$test_ns" client-a http://service-remote:8080/cgi-bin/ip "$client_ip"
    await 45 '混合 Service 的两个后端均被命中' mixed_backends

    k -n "$test_ns" delete pod server-b --timeout=90s
    await 60 '已删除后端从 EndpointSlice 消失' endpoints_are service-mixed '["server-a"]'
    await 30 '新连接只命中本地后端' only_local_backend
    create_pod "$test_ns" server-b "$node_b" server server
    refresh_endpoints
    await 60 '重建后端写入 EndpointSlice' endpoints_are service-mixed '["server-a","server-b"]'
    expect_http "$test_ns" client-a http://service-remote:8080/id server-b
    seen_a=0; seen_b=0
    await 45 '重建后两个后端均接收连接' mixed_backends
    k -n "$test_ns" delete svc service-local service-remote service-mixed --timeout=90s
    printf 'PASS: service\n'
}
