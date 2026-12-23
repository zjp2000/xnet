#!/usr/bin/env bash
set -euo pipefail

interrupt_probe() {
    if (( starting_probe_command )); then probe_term=1; else exit 143; fi
}

policy_paths() {
    local a_expect=$1 b_expect=$2 start=$SECONDS i group_dir starting_probe=0 pending_signal=0 failed=0
    local -a paths=(pod-local pod-remote svc-local svc-remote) urls=("$a_url" "$b_url" "$policy_local_url" "$policy_remote_url")
    local -a expected=("$a_expect" "$b_expect" "$a_expect" "$b_expect") status=()
    policy_group=$((policy_group + 1))
    group_dir=$work/policy-$policy_group
    for i in "${!paths[@]}"; do mkdir -p -- "$group_dir/${paths[i]}"; done
    for i in "${!paths[@]}"; do
        starting_probe=1
        (
            trap - ERR INT HUP
            trap stop_command EXIT
            command_pid='' starting_probe_command=0 probe_term=0
            trap interrupt_probe TERM
            probe_dir=$group_dir/${paths[i]}
            expect_http "$test_ns" client-a "${urls[i]}" "${expected[i]}"
        ) >"$group_dir/${paths[i]}/probe.log" 2>&1 &
        policy_pids[i]=$!
        starting_probe=0
        if (( pending_signal )); then interrupt "$pending_signal"; fi
    done
    for i in "${!paths[@]}"; do
        if wait "${policy_pids[i]}"; then status[i]=0; else status[i]=$?; failed=1; fi
        unset 'policy_pids[i]'
    done
    if (( timing )); then
        printf '[TIME] policy_group=%s local=%s remote=%s elapsed=%ss\n' \
            "$policy_group" "$a_expect" "$b_expect" "$((SECONDS - start))" >&2
    fi
    if (( failed )); then
        for i in "${!paths[@]}"; do
            (( status[i] != 0 )) || continue
            printf '[FAIL] policy_group=%s path=%s url=%s expected=%s exit=%s\n' \
                "$policy_group" "${paths[i]}" "${urls[i]}" "${expected[i]}" "${status[i]}" >&2
            cat "$group_dir/${paths[i]}/probe.log" >&2 || true
        done
        fail "策略探测组 $policy_group 失败"
    fi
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
    local old_uid new_uid policy_local_url policy_remote_url pod_cidr policy_group=0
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
