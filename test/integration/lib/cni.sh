#!/usr/bin/env bash
set -euo pipefail

require_cni() {
    local plugin dir found
    local -a dirs
    IFS=: read -ra dirs <<<"$CNI_PATH"
    for plugin in ipvlan host-local; do
        found=false
        for dir in "${dirs[@]}"; do
            if [[ -x $dir/$plugin ]]; then found=true; break; fi
        done
        "$found" || fail "CNI_PATH 中没有 $plugin：$CNI_PATH"
    done
}

cni() {
    local command=$1 node=$2 pod=$3 identity=${4:-$3} uid=${5:-uid-${4:-$3}} requested_ip=${6:-}
    local container=${7:-$pod} args="IgnoreUnknown=1;K8S_POD_NAMESPACE=lab;K8S_POD_NAME=$identity;K8S_POD_UID=$uid"
    local config output result_file prev rc
    if [[ -n $requested_ip ]]; then args+=";IP=$requested_ip"; fi
    config=$(jq -n --arg name "$name" --arg file "$work/$node.json" --arg dir "$work/cache" \
        '{cniVersion:"1.0.0",name:$name,type:"xnet",subnetFile:$file,dataDir:$dir}')
    if [[ $command == CHECK ]]; then
        result_file=$work/add-results/$node/$container.json
        [[ -s $result_file ]] || fail "CHECK 缺少容器 $container 的 ADD Result"
        prev=$(jq -c . "$result_file")
        config=$(jq --argjson result "$prev" '. + {prevResult:$result}' <<<"$config")
    fi
    if output=$(jq -n --argjson conf "$config" '$conf' |
        timeout 25 ip netns exec "${!node}" env CNI_COMMAND="$command" CNI_CONTAINERID="$container" CNI_ARGS="$args" \
            CNI_NETNS="/var/run/netns/$pod" CNI_IFNAME=eth0 "$bin_dir/xnet" | tee -a "$work/cni.log"); then
        if [[ $command == ADD ]]; then
            result_file=$work/add-results/$node/$container.json
            mkdir -p "$(dirname "$result_file")"
            printf '%s\n' "$output" >"$result_file"
        fi
        [[ -z $output ]] || printf '%s\n' "$output"
    else
        rc=$?
        [[ -z $output ]] || printf '%s\n' "$output"
        return "$rc"
    fi
}

assert_pod() {
    local pod=$1 result=$2 address=${3:-}
    jq -e --arg addr "$address" '
        (.ips | length == 1) and
        (.ips[0].address | endswith("/24")) and ($addr == "" or .ips[0].address == ($addr+"/24")) and
        (.ips[0].gateway == null) and
        any(.routes[]; .dst == "0.0.0.0/0" and .gw == null and .scope == 253)' <<<"$result" >/dev/null
    address=$(jq -er '.ips[0].address | split("/")[0]' <<<"$result")
    ip -n "$pod" -j -d -4 addr show dev eth0 | jq -e --arg addr "$address" '
        .[0] | .linkinfo.info_kind == "ipvlan" and .linkinfo.info_data.mode == "l3s" and
        any(.addr_info[]; .local == $addr and .prefixlen == 24)' >/dev/null
    ip -n "$pod" -j route show default | jq -e '
        length == 1 and .[0].dev == "eth0" and .[0].gateway == null and .[0].scope == "link"' >/dev/null
    [[ -z $(ip -n "$pod" -4 neigh show dev eth0 nud permanent) ]] || fail '不应创建永久邻居项'
}

add_pod() {
    local node=$1 pod=$2 address=$3 result
    shift 3
    result=$(cni ADD "$node" "$pod" "$@") || fail "ADD $pod：$result"
    assert_pod "$pod" "$result" "$address"
}

add_baseline_pods() {
    add_pod a "$pa" 172.24.0.2
    add_pod a "$pa2" 172.24.0.3
    add_pod b "$pb" 172.24.1.2
}

assert_pod_removed() {
    local pod=$1 container=${2:-$1}
    [[ ! -e $work/cache/$container ]] || fail "残留 Delegate Cache：$container"
    if ip -n "$pod" link show dev eth0 >/dev/null 2>&1; then fail "残留 Pod eth0：$pod"; fi
}

assert_ipam_released() {
    local addr=$1
    if [[ -n $addr ]]; then
        [[ ! -e /var/lib/cni/networks/$name/$addr ]] || fail "残留 IPAM 地址：$addr"
    elif compgen -G "/var/lib/cni/networks/$name/[0-9]*" >/dev/null; then
        fail 'ADD/DEL 后残留 IPAM 地址'
    fi
}

remove_baseline_pods() {
    cni DEL a "$pa"
    cni DEL a "$pa2"
    cni DEL b "$pb"
    cni DEL a "$pa"
    local pod
    for pod in "$pa" "$pa2" "$pb"; do assert_pod_removed "$pod"; done
    assert_ipam_released ""
}

assert_rollback() {
    ip -n "$pa" route add default dev lo
    if cni ADD a "$pa" >"$work/rollback.log" 2>&1; then fail '默认路由冲突时 ADD 应失败'; fi
    grep -F 'configure Pod default route' "$work/rollback.log"
    assert_pod_removed "$pa"
    assert_ipam_released ""
}
