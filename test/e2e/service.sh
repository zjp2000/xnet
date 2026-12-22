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
    for _ in {1..8}; do request "$test_ns" client-a http://service-mixed:8080/id server-a || return 1; done
}

service() {
    local seen_a=0 seen_b=0
    create_service service-local '{"xnet.io/pod":"server-a"}'
    create_service service-remote '{"xnet.io/pod":"server-b"}'
    create_service service-mixed '{"role":"server"}'
    await 60 '本地 Service EndpointSlice' endpoints_are service-local '["server-a"]'
    await 60 '远端 Service EndpointSlice' endpoints_are service-remote '["server-b"]'
    await 60 '混合 Service EndpointSlice' endpoints_are service-mixed '["server-a","server-b"]'
    expect_http "$test_ns" client-a http://service-local:8080/id server-a
    expect_http "$test_ns" client-a http://service-remote:8080/id server-b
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
