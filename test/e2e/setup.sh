#!/usr/bin/env bash
set -euo pipefail

validate_options() {
    case $suite in all|connectivity|service|policy|lifecycle) ;; *) fail "未知套件：$suite" ;; esac
    case $keep in 0|1) ;; *) fail 'KEEP_CLUSTER 必须为 0 或 1' ;; esac
    (( $# == 0 )) || fail '请通过 SUITE、KEEP_CLUSTER 等环境变量设置选项'
}

check_dependencies() {
    stage 'Checking dependencies'
    [[ $(uname -s) == Linux ]] || fail '需要 Linux'
    local tool
    for tool in "$kind" docker kubectl helm jq curl python3 sha256sum tar timeout; do
        command -v "$tool" >/dev/null || fail "缺少命令 $tool"
    done
    timeout 15s docker info --format '{{.OSType}}' | grep -Fx linux >/dev/null || fail '需要可用的 Linux Docker daemon'
    "$kind" version
    docker version --format 'Docker {{.Server.Version}}'
    helm version --short
    uname -r
}

build_xnet_image() {
    stage 'Building XNet image'
    if docker image inspect "$e2e_image" >/dev/null 2>&1; then fail "镜像标签已存在：$e2e_image"; fi
    image_attempted=1
    # Same Dockerfile/build context as make image, but never uses the caller's IMAGE.
    run_timed 1800s docker build -t "$e2e_image" "$repo"
    image_id=$(docker image inspect --format '{{.Id}}' "$e2e_image")
}

prepare_test_images() {
    stage 'Preparing test images'
    local image
    for image in "$E2E_SERVER_IMAGE" "$E2E_CLIENT_IMAGE"; do
        docker image inspect "$image" >/dev/null 2>&1 || run_timed 300s docker pull "$image"
    done
}

record_nodes() {
    local ids
    ids=$(timeout 15s docker ps -aq --no-trunc --filter "label=io.x-k8s.kind.cluster=$cluster_name") || return 1
    owned_ids=()
    if [[ -n $ids ]]; then mapfile -t owned_ids <<<"$ids"; fi
    nodes_recorded=1
}

create_cluster() {
    stage 'Creating kind cluster'
    local clusters existing rc=0
    clusters=$("$kind" get clusters)
    existing=$(docker ps -aq --filter "label=io.x-k8s.kind.cluster=$cluster_name")
    if grep -Fxq -- "$cluster_name" <<<"$clusters" || [[ -n $existing ]]; then fail "集群已存在：$cluster_name"; fi
    cluster_attempted=1
    # Retain partial nodes until our EXIT trap has collected diagnostics.
    run_timed 300s "$kind" create cluster --name "$cluster_name" --config "$repo/test/e2e/kind.yaml" \
        --kubeconfig "$KUBECONFIG" --image "$node_image" --retain --wait 0s || rc=$?
    record_nodes || fail '无法记录 kind 节点容器 ID'
    [[ ! -f $KUBECONFIG ]] || chmod 600 "$KUBECONFIG"
    (( rc == 0 )) || return "$rc"
    (( ${#owned_ids[@]} == 3 )) || fail 'kind 未创建预期的三个节点'
    local id name
    for id in "${owned_ids[@]}"; do
        name=$(docker inspect --format '{{.Name}}' "$id")
        node_ids[${name#/}]=$id
    done
    for name in "${nodes[@]}"; do
        [[ -n ${node_ids[$name]:-} ]] || fail "缺少 kind 节点 $name"
    done
}

wait_for_apiserver() {
    stage 'Waiting for API Server and PodCIDRs'
    await 120 'API Server /readyz' k get --raw=/readyz
    await 90 '三个 Node 分配 IPv4 PodCIDR' podcidrs_ready
}

podcidrs_ready() {
    k get nodes -o json | jq -e '.items | length == 3 and all(.[]; (.spec.podCIDR // "" | contains(".")) and (.spec.podCIDRs | length == 1))'
}

plugin_available() {
    docker exec -e CNI_COMMAND=VERSION "$1" "/opt/cni/bin/$2" | jq -e '.supportedVersions | index("1.0.0") != null' >/dev/null
}

install_plugin() {
    local id=$1 plugin=$2 arch=$3 version=v1.8.0 checksum archive
    case $arch in
        amd64) checksum=ab3bda535f9d90766cccc90d3dddb5482003dd744d7f22bcf98186bf8eea8be6 ;;
        arm64) checksum=57ce466fc3b79db1f19b8f4c63e07a1112306efa53c94fe810a2150dd9e07ddb ;;
        *) fail "不支持的 CNI 插件架构：$arch" ;;
    esac
    archive=cni-plugins-linux-$arch-$version.tgz
    if [[ ! -f $work/$archive ]]; then
        curl -fsSL --retry 2 --max-time 120 -o "$work/$archive" \
            "https://github.com/containernetworking/plugins/releases/download/$version/$archive"
        printf '%s  %s\n' "$checksum" "$work/$archive" | sha256sum -c -
    fi
    tar -xzf "$work/$archive" -C "$work" "./$plugin"
    docker cp "$work/$plugin" "$id:/opt/cni/bin/$plugin"
    plugin_available "$id" "$plugin" || fail "安装后 $plugin 不支持 CNI 1.0.0"
    docker exec "$id" "/opt/cni/bin/$plugin" --version
}

probe_node() {
    local node=$1
    # All mutable probes are inside this test node's private namespaces.
    timeout -k 2s 30s docker exec -i "${node_ids[$node]}" bash -se <<'BASH' || fail "$node 网络能力探测失败；请检查宿主机 IPvLAN L3S、netns、nftables、conntrack、iptables 和 Docker 权限"
set -euo pipefail
trap 'ip netns del xnet-probe; ip link del xnet-probe 2>/dev/null || true' EXIT
ip netns add xnet-probe
ip link add xnet-probe link eth0 type ipvlan mode l3s
ip link set xnet-probe netns xnet-probe
ip -n xnet-probe addr add 198.18.0.1/32 dev xnet-probe
ip -n xnet-probe link set xnet-probe up
ip -n xnet-probe route add default dev xnet-probe
ip -n xnet-probe route add 198.19.0.0/24 via 198.18.0.2 dev xnet-probe onlink
ip netns exec xnet-probe nft add table inet xnet_probe
ip netns exec xnet-probe nft 'add chain inet xnet_probe output { type filter hook output priority 0; policy accept; }'
ip netns exec xnet-probe nft add rule inet xnet_probe output ct state established,related accept
ip netns exec xnet-probe conntrack -L >/dev/null
ip netns exec xnet-probe iptables -t nat -A POSTROUTING -j SNAT --to-source 198.18.0.2
test "$(sysctl -n net.ipv4.ip_forward)" = 1
BASH
}

prepare_nodes() {
    stage 'Preparing CNI plugins and probing node networking'
    local node id plugin arch internal_ip config pod_cidr service_cidr subnets peer
    config=$(k -n kube-system get configmap kubeadm-config -o json | jq -er '.data.ClusterConfiguration')
    pod_cidr=$(awk '$1 == "podSubnet:" {print $2}' <<<"$config")
    service_cidr=$(awk '$1 == "serviceSubnet:" {print $2}' <<<"$config")
    subnets=$(docker network inspect kind --format '{{json .IPAM.Config}}')
    python3 - "$pod_cidr" "$service_cidr" "$subnets" <<'PY'
import ipaddress, json, sys
pod, service = (ipaddress.IPv4Network(cidr) for cidr in sys.argv[1:3])
if pod.overlaps(service):
    sys.exit('PodCIDR 与 ServiceCIDR 重叠')
for config in json.loads(sys.argv[3]):
    subnet = ipaddress.ip_network(config['Subnet'])
    if subnet.version == 4 and (subnet.overlaps(pod) or subnet.overlaps(service)):
        sys.exit(f'kind Docker 网络 {subnet} 与 Kubernetes CIDR 重叠')
PY
    for node in "${nodes[@]}"; do
        id=${node_ids[$node]}
        internal_ip=$(k get node "$node" -o json | jq -er '.status.addresses[] | select(.type == "InternalIP") | .address')
        node_ips["$node"]=$internal_ip
        docker inspect "$id" --format '{{json .NetworkSettings.Networks}}' | jq -e --arg ip "$internal_ip" '.kind.IPAddress == $ip' >/dev/null
        docker exec "$id" ip -j -4 addr show dev eth0 | jq -e --arg ip "$internal_ip" 'any(.[].addr_info[]; .local == $ip)' >/dev/null || fail "$node eth0 地址不匹配 InternalIP"
        docker exec "$id" crictl info | jq -e '.config.cni | .confDir == "/etc/cni/net.d" and
            ((.binDirs // [] | index("/opt/cni/bin")) != null or .binDir == "/opt/cni/bin") and .maxConfNum == 1' >/dev/null || fail "$node containerd CNI 路径不匹配 Chart"
        docker exec "$id" sh -ec 'test -d /opt/cni/bin && test -d /etc/cni/net.d && mkdir -p /run/xnet /run/netns &&
            test -z "$(find /etc/cni/net.d -maxdepth 1 \( -name "*.conf" -o -name "*.conflist" -o -name "*.json" \) -print)"' || fail "$node 已有 CNI 配置或目录不可用"
        arch=$(docker exec "$id" dpkg --print-architecture)
        for plugin in ipvlan host-local portmap; do
            if ! plugin_available "$id" "$plugin" 2> /dev/null; then
                install_plugin "$id" "$plugin" "$arch"
            else
                docker exec "$id" "/opt/cni/bin/$plugin" --version
            fi
        done
        probe_node "$node"
    done
    for node in "${nodes[@]}"; do
        for peer in "${nodes[@]}"; do
            [[ $node == "$peer" ]] && continue
            docker exec "${node_ids[$node]}" timeout 5s bash -ec 'echo >/dev/tcp/$1/10250' -- "${node_ips[$peer]}" || fail "$node 无法直连 $peer InternalIP"
        done
    done
    # CoreDNS already drops ALL capabilities; the unused storage provisioner does not.
    k -n local-path-storage delete deployment local-path-provisioner --ignore-not-found --timeout=90s
}

load_images() {
    stage 'Loading images'
    local current expected
    current=$(docker ps -aq --no-trunc --filter "label=io.x-k8s.kind.cluster=$cluster_name" | sort)
    expected=$(printf '%s\n' "${owned_ids[@]}" | sort)
    [[ $current == "$expected" ]] || fail "kind 节点已被外部删除或替换：$cluster_name"
    run_timed 180s "$kind" load docker-image "$e2e_image" "$E2E_SERVER_IMAGE" "$E2E_CLIENT_IMAGE" --name "$cluster_name"
}

deploy_xnet() {
    stage 'Deploying XNet'
    # Explicit kubeconfig/context plus no user Helm API-server/credential overrides.
    unset HELM_KUBEAPISERVER HELM_KUBETOKEN HELM_KUBECAFILE HELM_KUBEASUSER HELM_KUBEASGROUPS HELM_KUBEINSECURE_SKIP_TLS_VERIFY HELM_KUBETLS_SERVER_NAME
    HELM_DRIVER=secret run_timed 310s helm install xnet "$repo/charts/xnet" \
        --kubeconfig "$KUBECONFIG" --kube-context "$kind_context" --namespace "$NAMESPACE" \
        --set-string image="$e2e_image" --set-string masterInterface=eth0 --set networkPolicy.enabled=true --timeout 5m
}

wait_for_xnet() {
    stage 'Waiting for XNet agents'
    await 180 '三个 XNet Agent Ready' xnet_ready
}

xnet_ready() {
    k -n "$NAMESPACE" get ds kube-xnet-ds -o json | jq -e '.status | .desiredNumberScheduled == 3 and .numberReady == 3 and .updatedNumberScheduled == 3'
}

wait_for_nodes() {
    stage 'Waiting for Kubernetes nodes'
    await 180 '三个 Node Ready' nodes_ready
}

nodes_ready() {
    k get nodes -o json | jq -e '.items | length == 3 and all(.[]; any(.status.conditions[]; .type == "Ready" and .status == "True"))'
}

wait_for_coredns() {
    stage 'Waiting for CoreDNS'
    await 180 'CoreDNS Ready' coredns_ready
}

coredns_ready() {
    k -n kube-system get deployment coredns -o json | jq -e '.status.readyReplicas == .spec.replicas and .spec.replicas > 0'
}

verify_agent() {
    local node=$1 agent pod cidr
    agent=$(agent_on "$node") || return 1
    pod=$(jq -er '.metadata.name' <<<"$agent") || return 1
    cidr=$(k get node "$node" -o jsonpath='{.spec.podCIDR}') || return 1
    jq -e --arg image "$e2e_image" '.spec.containers[] | select(.name == "kube-xnet") | .image == $image and (.args | index("-network-policy=true") != null)' <<<"$agent" >/dev/null || return 1
    k -n "$NAMESPACE" exec "$pod" -c kube-xnet -- cat /run/xnet/subnet.json |
        jq -e --arg cidr "$cidr" '.nodeCIDR == $cidr and .masterInterface == "eth0" and .policyDir == "/run/xnet/subnet.json.policy"' >/dev/null || return 1
    k -n "$NAMESPACE" exec "$pod" -c kube-xnet -- sh -ec 'test -d /run/xnet/subnet.json.policy && nft list table inet xnet_policy >/dev/null'
}

proxy_ready() {
    k -n kube-system get ds kube-proxy -o json | jq -e '.status | .desiredNumberScheduled == 3 and .numberReady == 3'
}

verify_cluster() {
    stage 'Verifying network environment'
    local ds node proxy_config proxy_mode kindnet
    ds=$(k -n "$NAMESPACE" get daemonset kube-xnet-ds -o json)
    ds_uid=$(jq -er '.metadata.uid' <<<"$ds")
    jq -e '.spec.template.spec.containers[] | select(.name == "kube-xnet") | .args | index("-network-policy=true") != null' <<<"$ds" >/dev/null || fail 'DaemonSet 未启用 NetworkPolicy'
    proxy_config=$(k -n kube-system get configmap kube-proxy -o json | jq -er '.data["config.conf"]')
    proxy_mode=$(awk '$1 == "mode:" {gsub(/["\047]/, "", $2); print $2}' <<<"$proxy_config")
    [[ $proxy_mode == iptables ]] || fail "需要 kube-proxy iptables 模式，实际为 $proxy_mode"
    await 180 '三个 kube-proxy Ready' proxy_ready
    for node in "${nodes[@]}"; do
        await 30 "$node 上的策略配置和 nftables 规则" verify_agent "$node"
        docker exec "${node_ids[$node]}" sh -ec 'test "$(find /etc/cni/net.d -maxdepth 1 \( -name "*.conf" -o -name "*.conflist" -o -name "*.json" \))" = /etc/cni/net.d/10-xnet.conflist'
        docker exec "${node_ids[$node]}" cat /etc/cni/net.d/10-xnet.conflist | jq -e '[.plugins[].type] == ["xnet","portmap"]' >/dev/null
    done
    kindnet=$(k -n kube-system get ds kindnet --ignore-not-found -o name)
    [[ -z $kindnet ]] || fail 'kindnet 不应存在'
    printf '[E2E] Cluster: %s; Workers: %s, %s\n' "$cluster_name" "$node_a" "$node_b"
}

setup_test_resources() {
    stage 'Creating baseline test resources'
    create_namespace "$test_ns"
    create_pod "$test_ns" server-a "$node_a" server server
    create_pod "$test_ns" server-b "$node_b" server server
    create_pod "$test_ns" client-a "$node_a" client client
    create_pod "$test_ns" client-b "$node_b" client client
    refresh_endpoints
    expect_http "$test_ns" client-a "$a_url" server-a
    expect_http "$test_ns" client-a "$b_url" server-b
    expect_http "$test_ns" client-b "$a_url" server-a
    expect_http "$test_ns" client-b "$b_url" server-b
    await 30 'Kubernetes DNS' k -n "$test_ns" exec server-a -- nslookup kubernetes.default.svc
}

refresh_endpoints() {
    server_a=$(pod_ip "$test_ns" server-a)
    server_b=$(pod_ip "$test_ns" server-b)
    a_url=http://$server_a:8081/id
    b_url=http://$server_b:8081/id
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
