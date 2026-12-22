#!/usr/bin/env bash
set -euo pipefail

ipv4_number() {
    local a b c d
    IFS=. read -r a b c d <<<"$1"
    [[ $a =~ ^[0-9]{1,3}$ && $b =~ ^[0-9]{1,3}$ && $c =~ ^[0-9]{1,3}$ && $d =~ ^[0-9]{1,3}$ ]] || return 1
    (( 10#$a < 256 && 10#$b < 256 && 10#$c < 256 && 10#$d < 256 )) || return 1
    printf '%u\n' "$(( (10#$a << 24) + (10#$b << 16) + (10#$c << 8) + 10#$d ))"
}

check_pod_cidr() {
    local pod=$1 node=$2 cidr ip addr network bits
    ip=$(pod_ip "$test_ns" "$pod")
    cidr=$(k get node "$node" -o json | jq -er '.spec.podCIDR')
    bits=${cidr#*/}
    [[ $bits =~ ^([0-9]|[12][0-9]|3[012])$ ]] || fail "无效 NodeCIDR: $cidr"
    if ! addr=$(ipv4_number "$ip") || ! network=$(ipv4_number "${cidr%/*}"); then
        fail "预期 IPv4 地址，实际 $ip / $cidr"
    fi
    (( (addr >> (32-bits)) == (network >> (32-bits)) )) || fail "$pod 的 IP $ip 不属于 $node 的 $cidr"
}

connectivity() {
    local pods=(server-a client-a server-b client-b) pod i host_port host_ip xnet_ip external_ip result
    for i in "${!pods[@]}"; do check_pod_cidr "${pods[i]}" "${workers[i/2]}"; done
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-a "$b_url" server-b
    expect_http "$test_ns" client-b "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b
    await 15 'Kubernetes DNS' k -n "$test_ns" exec server-a -- nslookup kubernetes.default.svc

    # A test-owned hostNetwork Pod exercises the local host path without touching the node filesystem.
    host_port=$((18000 + 16#${run_id:0:4} % 2000))
    create_pod "$test_ns" host-a "$node_a" host host "" "$host_port"
    host_ip=$(pod_ip "$test_ns" host-a)
    xnet_ip=$(k -n "$test_ns" exec host-a -- ip -4 addr show dev xnet | awk '/inet / {sub(/\/.*/, "", $2); print $2}')
    ipv4_number "$xnet_ip" >/dev/null || fail '无法读取宿主机 xnet IPv4 地址'
    expect_http "$test_ns" client-a "http://$xnet_ip:$host_port/id" host-a
    result=$(k -n "$test_ns" exec host-a -- wget -qO- -T 3 "$a_url")
    [[ $result == server-a ]] || fail '宿主机到本节点 Pod HTTP 路径失败'
    k -n "$test_ns" delete pod host-a --wait=false

    if [[ -n ${E2E_EXTERNAL_URL:-} ]]; then
        [[ $E2E_EXTERNAL_URL =~ ^http://[^/@?[:space:]]+(/[^?#[:space:]]*)?$ ]] || fail '外部 URL 须为不含认证、查询参数的 HTTP 地址'
        external_ip=${E2E_SNAT_IP:-$host_ip}
        ipv4_number "$external_ip" >/dev/null || fail 'E2E_SNAT_IP 须为父接口的出口 IPv4 地址'
        expect_http "$test_ns" client-a "$E2E_EXTERNAL_URL" "$external_ip"
    else
        printf 'SKIP: 外部 SNAT（未设置 E2E_EXTERNAL_URL；目标 HTTP 正文需返回连接源 IPv4）\n'
    fi

    pod=server-a
    k -n "$test_ns" delete pod "$pod" --timeout=90s
    create_pod "$test_ns" "$pod" "$node_a" server server
    server_a=$(pod_ip "$test_ns" "$pod")
    a_url=http://$server_a:8081/id
    check_pod_cidr "$pod" "$node_a"
    expect_http "$test_ns" client-b "$a_url" server-a
    printf 'PASS: connectivity\n'
}
