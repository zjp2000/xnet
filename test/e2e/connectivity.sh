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

start_echo() {
    local ip existing
    existing=$(docker ps -aq --filter "name=^/$echo_name\$")
    [[ -z $existing ]] || fail "回显容器已存在：$echo_name"
    echo_attempted=1
    # BusyBox httpd supplies REMOTE_ADDR to CGI; normalize IPv4-mapped IPv6.
    # shellcheck disable=SC2016
    docker run -d --name "$echo_name" --label "xnet.io/test-run=$run_id" --cidfile "$work/echo.cid" \
        --network kind --user 65532:65532 --cap-drop ALL "$E2E_SERVER_IMAGE" sh -ec '
        mkdir -p /tmp/www/cgi-bin
        printf "%s\n" "#!/bin/sh" "$1" >/tmp/www/cgi-bin/ip
        chmod +x /tmp/www/cgi-bin/ip
        exec httpd -f -p 8080 -h /tmp/www' -- \
        'addr=${REMOTE_ADDR#\[}; addr=${addr%\]}; printf "Content-Type: text/plain\r\n\r\n%s\n" "${addr#::ffff:}"'
    ip=$(docker inspect "$(<"$work/echo.cid")" --format '{{(index .NetworkSettings.Networks "kind").IPAddress}}')
    ipv4_number "$ip" >/dev/null || fail '无法获取 SNAT 回显容器 IPv4'
    echo_url=http://$ip:8080/cgi-bin/ip
}

connectivity() {
    local pods=(server-a client-a server-b client-b) pod i host_port xnet_ip result
    for i in "${!pods[@]}"; do check_pod_cidr "${pods[i]}" "${workers[i/2]}"; done
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-a "$b_url" server-b
    expect_http "$test_ns" client-b "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b
    await 15 'Kubernetes DNS' k -n "$test_ns" exec server-a -- nslookup kubernetes.default.svc

    # A test-owned hostNetwork Pod exercises the local host path without touching the node filesystem.
    host_port=$((18000 + 16#${run_id:0:4} % 2000))
    create_pod "$test_ns" host-a "$node_a" host host "" "$host_port"
    xnet_ip=$(k -n "$test_ns" exec host-a -- ip -4 addr show dev xnet | awk '/inet / {sub(/\/.*/, "", $2); print $2}')
    ipv4_number "$xnet_ip" >/dev/null || fail '无法读取宿主机 xnet IPv4 地址'
    expect_http "$test_ns" client-a "http://$xnet_ip:$host_port/id" host-a
    result=$(k -n "$test_ns" exec host-a -- wget -qO- -T 3 "$a_url")
    [[ $result == server-a ]] || fail '宿主机到本节点 Pod HTTP 路径失败'
    k -n "$test_ns" delete pod host-a --wait=false

    # External to the Pod network, not a public Internet test.
    start_echo
    expect_http "$test_ns" client-a "$echo_url" "${node_ips[$node_a]}"
    expect_http "$test_ns" client-b "$echo_url" "${node_ips[$node_b]}"

    pod=server-a
    k -n "$test_ns" delete pod "$pod" --timeout=90s
    create_pod "$test_ns" "$pod" "$node_a" server server
    refresh_endpoints
    check_pod_cidr "$pod" "$node_a"
    expect_http "$test_ns" client-b "$a_url" server-a
    printf 'PASS: connectivity\n'
}
