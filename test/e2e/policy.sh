#!/usr/bin/env bash
set -euo pipefail

policy_paths() {
    local a_expect=$1 b_expect=$2
    expect_http "$test_ns" client-a "$a_url" "$a_expect"
    expect_http "$test_ns" client-a "$b_url" "$b_expect"
    expect_http "$test_ns" client-a "$policy_local_url" "$a_expect"
    expect_http "$test_ns" client-a "$policy_remote_url" "$b_expect"
}

startup_probe_blocked() {
    local results init_results
    init_results=$(k -n "$test_ns" logs startup-probe -c init-probe) || return 1
    results=$(k -n "$test_ns" logs startup-probe -c test) || return 1
    printf '%s\n' "$init_results" "$results" >"$work/startup-probe.log"
    [[ $init_results == $'result:28:0.000000\nresult:28:0.000000\nresult:28:0.000000' ]] || { printf 'Init Container 探测异常：%s\n' "$init_results" >&2; return 1; }
    if grep -qvx 'result:28:0.000000' <<<"$results" && [[ -n $results ]]; then
        printf '启动探测出现非策略超时：\n%s\n' "$results" >&2
        return 1
    fi
    [[ $(grep -cx 'result:28:0.000000' <<<"$results" || true) -ge 3 ]]
}

policy() {
    local old_uid new_uid policy_local_url policy_remote_url pod_cidr
    create_service policy-local '{"xnet.io/pod":"server-a"}'
    create_service policy-remote '{"xnet.io/pod":"server-b"}'
    await 30 '本地策略 Service EndpointSlice' endpoints_are policy-local '["server-a"]'
    await 30 '远端策略 Service EndpointSlice' endpoints_are policy-remote '["server-b"]'
    policy_local_url=http://$(k -n "$test_ns" get svc policy-local -o jsonpath='{.spec.clusterIP}'):8080/id
    policy_remote_url=http://$(k -n "$test_ns" get svc policy-remote -o jsonpath='{.spec.clusterIP}'):8080/id
    create_namespace "$peer_ns"
    create_pod "$peer_ns" peer-client "$node_b" client client
    expect_http "$peer_ns" peer-client "$a_url" server-a
    policy_paths server-a server-b
    apply_policy "$test_ns" deny-in '{"podSelector":{"matchLabels":{"role":"server"}},"policyTypes":["Ingress"]}'
    policy_paths drop drop
    apply_policy "$test_ns" deny-out '{"podSelector":{"matchLabels":{"role":"client"}},"policyTypes":["Egress"]}'
    policy_paths drop drop # Both directions deny new connections.
    apply_policy "$test_ns" in-allow '{"podSelector":{"matchLabels":{"role":"server"}},"policyTypes":["Ingress"],
        "ingress":[{"from":[{"podSelector":{"matchLabels":{"role":"client"}}}],"ports":[{"port":"web"}]}]}'
    policy_paths drop drop # Ingress allow cannot override Egress denial.
    k -n "$test_ns" delete networkpolicy deny-out --wait=false
    policy_paths server-a server-b

    expect_http "$peer_ns" peer-client "$a_url" drop
    apply_policy "$test_ns" peer-in '{"podSelector":{"matchLabels":{"role":"server"}},"policyTypes":["Ingress"],
        "ingress":[{"from":[{"namespaceSelector":{"matchLabels":{"access":"open"}}}]}]}'
    k label namespace "$peer_ns" access=open
    expect_http "$peer_ns" peer-client "$a_url" server-a
    apply_policy "$test_ns" peer-in '{"podSelector":{"matchLabels":{"role":"server"}},"policyTypes":["Ingress"],
        "ingress":[{"from":[{"namespaceSelector":{"matchLabels":{"access":"open"}},
                              "podSelector":{"matchLabels":{"trusted":"yes"}}}]}]}'
    expect_http "$peer_ns" peer-client "$a_url" drop
    k -n "$peer_ns" label pod peer-client trusted=yes
    expect_http "$peer_ns" peer-client "$a_url" server-a
    k label namespace "$peer_ns" access=closed --overwrite
    expect_http "$peer_ns" peer-client "$a_url" drop

    apply_policy "$test_ns" deny-out '{"podSelector":{"matchLabels":{"role":"client"}},"policyTypes":["Egress"]}'
    policy_paths drop drop # Ingress alone is insufficient.
    apply_policy "$test_ns" out-allow '{"podSelector":{"matchLabels":{"role":"client"}},"policyTypes":["Egress"],
        "egress":[{"to":[{"podSelector":{"matchLabels":{"role":"server"}}}],"ports":[{"port":"web"}]}]}'
    policy_paths server-a server-b
    k -n "$test_ns" delete networkpolicy in-allow --wait=false
    policy_paths drop drop # Egress alone is insufficient.
    clear_policies
    policy_paths server-a server-b

    pod_cidr=$(k -n kube-system get configmap kubeadm-config -o json | jq -er '.data.ClusterConfiguration' |
        awk '$1 == "podSubnet:" {print $2}')
    [[ -n $pod_cidr ]] || fail '无法读取集群 PodCIDR'
    expect_http "$test_ns" client-a "http://$server_a:8083/id" server-a
    # Limit the address match to PodCIDR so neither ClusterIP can match before DNAT.
    apply_policy "$test_ns" ip-range "{\"podSelector\":{\"matchLabels\":{\"role\":\"client\"}},\"policyTypes\":[\"Egress\"],
        \"egress\":[{\"to\":[{\"ipBlock\":{\"cidr\":\"$pod_cidr\",\"except\":[\"$server_b/32\"]}}],
                     \"ports\":[{\"port\":8080,\"endPort\":8082}]}]}"
    policy_paths server-a drop # Use direct IPs; the port range does not allow DNS.
    expect_http "$test_ns" client-a "http://$server_a:8083/id" drop
    # The remote Service uses frontend port 8080, but only its backend port 8081 is allowed.
    apply_policy "$test_ns" ip-union "{\"podSelector\":{\"matchLabels\":{\"role\":\"client\"}},\"policyTypes\":[\"Egress\"],
        \"egress\":[{\"to\":[{\"ipBlock\":{\"cidr\":\"$server_b/32\"}}],\"ports\":[{\"port\":8081}]}]}"
    policy_paths server-a server-b
    expect_http "$test_ns" client-a "http://$server_a:8083/id" drop
    clear_policies
    expect_http "$test_ns" client-a "http://$server_a:8083/id" server-a

    apply_policy "$test_ns" startup-deny '{"podSelector":{"matchLabels":{"role":"startup"}},"policyTypes":["Egress"]}'
    create_pod "$test_ns" startup-probe "$node_a" startup first "$a_url"
    await 15 '容器启动后的前三次新连接均被阻断' startup_probe_blocked
    old_uid=$(k -n "$test_ns" get pod startup-probe -o json | jq -er '.metadata.uid')
    k -n "$test_ns" delete pod startup-probe --timeout=90s
    create_pod "$test_ns" startup-probe "$node_a" replacement client
    new_uid=$(k -n "$test_ns" get pod startup-probe -o json | jq -er '.metadata.uid')
    [[ $new_uid != "$old_uid" ]] || fail '重建后 Pod UID 未改变'
    expect_http "$test_ns" startup-probe "$a_url" server-a
    clear_policies
    policy_paths server-a server-b
    k -n "$test_ns" delete svc policy-local policy-remote --timeout=90s
    k -n "$test_ns" delete pod startup-probe --timeout=90s
    k -n "$peer_ns" delete pod peer-client --timeout=90s
    printf 'PASS: policy（启动探测从 Init Container 和主容器入口开始；不观察 CNI ADD 内部窗口）\n'
}
