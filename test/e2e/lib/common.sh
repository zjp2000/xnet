#!/usr/bin/env bash
set -euo pipefail

# BusyBox httpd supplies REMOTE_ADDR to CGI; normalize IPv4-mapped IPv6.
# shellcheck disable=SC2016
peer_cgi='addr=${REMOTE_ADDR#\[}; addr=${addr%\]}; printf "Content-Type: text/plain\r\n\r\n%s\n" "${addr#::ffff:}"'

fail() { printf '[FAIL] %s: %s\n' "$phase" "$*" >&2; exit 1; }
stage_elapsed() {
    if (( timing )); then printf '[TIME] stage="%s" elapsed=%ss\n' "$phase" "$((SECONDS - stage_started))" >&2; fi
}

stage() {
    stage_elapsed
    phase=$* stage_started=$SECONDS
    printf '\n[E2E] %s\n' "$phase"
}

# Wait in the shell so INT/TERM/HUP can stop a long-running subprocess before cleanup.
run_timed() {
    local duration=$1 rc=0
    shift
    timeout -k 10s "$duration" "$@" &
    command_pid=$!
    wait "$command_pid" || rc=$?
    command_pid=''
    return "$rc"
}

k() {
    local limit=110 request_limit=15
    # Streaming exec/logs also need a wall-clock timeout; polling shares its deadline.
    case $* in *' exec '*|*' logs '*) limit=20 ;; esac
    if [[ -n ${wait_deadline:-} ]]; then
        local remaining=$((wait_deadline - SECONDS))
        (( remaining > 0 )) || { printf '等待期限已到，未执行 kubectl\n' >&2; return 1; }
        if (( remaining < limit )); then limit=$remaining; fi
        if (( limit < request_limit )); then request_limit=$limit; fi
    fi
    [[ -s $KUBECONFIG ]] || return 1
    local -a cmd=(timeout -k 2s "${limit}s" kubectl --kubeconfig="$KUBECONFIG" --context="$kind_context"
        --request-timeout="${request_limit}s" "$@")
    "${cmd[@]}"
}

await() {
    local seconds=$1 what=$2 start=$SECONDS wait_deadline attempt_log=$work/last-attempt.log
    shift 2
    wait_deadline=$((SECONDS + seconds))
    while true; do
        if "$@" >"$attempt_log" 2>&1; then return 0; fi
        if (( SECONDS + 1 >= wait_deadline )); then
            tail -n 15 "$attempt_log" >&2
            fail "等待 $what 超时（$((SECONDS-start))s）"
        fi
        sleep 0.5
    done
}

labels() { jq -cn --arg id "$run_id" '{"app.kubernetes.io/managed-by":"xnet-e2e","xnet.io/test-run":$id}'; }

create_namespace() {
    jq -cn --arg ns "$1" --argjson labels "$test_labels" \
        '{apiVersion:"v1",kind:"Namespace",metadata:{name:$ns,labels:$labels}}' | k create -f -
}

pod_ready() {
    local ns=$1 pod=$2 expected_node=${3-} json fields actual_run actual_node ready ip deleting
    if ! json=$(k -n "$ns" get pod "$pod" -o json); then
        printf 'Pod %s/%s API 获取失败\n' "$ns" "$pod" >&2
        return 1
    fi
    [[ -n $json ]] || { printf 'Pod %s/%s API 返回空响应\n' "$ns" "$pod" >&2; return 1; }
    if [[ -z ${3+x} ]]; then
        jq -e 'any(.status.conditions[]?; .type == "Ready" and .status == "True")' <<<"$json" >/dev/null || return 1
        return 0
    fi
    if ! fields=$(jq -er '
        [(.metadata.labels["xnet.io/test-run"] // "<missing>"),
         (.spec.nodeName // ""),
         ([.status.conditions[]? | select(.type == "Ready") | .status][0] // "<missing>"),
         (.status.podIP // ""),
         (.metadata.deletionTimestamp // "")] | @tsv' <<<"$json"); then
        printf 'Pod %s/%s JSON 解析失败\n' "$ns" "$pod" >&2
        return 1
    fi
    IFS=$'\t' read -r actual_run actual_node ready ip deleting <<<"$fields" || {
        printf 'Pod %s/%s 状态解析失败\n' "$ns" "$pod" >&2
        return 1
    }
    [[ $actual_run == "$run_id" && -z $deleting && $actual_node == "$expected_node" && -n $ip && $ready == True ]] && return 0
    printf 'Pod %s/%s 未就绪：run_id=%s (expected %s) node=%s (expected %s) Ready=%s IP=%s deleting=%s\n' \
        "$ns" "$pod" "$actual_run" "$run_id" "$actual_node" "$expected_node" "$ready" "$ip" "${deleting:-<none>}" >&2
    return 1
}

pod_ip() { k -n "$1" get pod "$2" -o json | jq -er '.status.podIP'; }

submit_pod() {
    local ns=$1 pod=$2 node=$3 role=$4 kind=$5 target=${6:-} port=${7:-8081}
    local image command net=false ports='[]' readiness='null'
    case $kind in
        server|host)
            image=$E2E_SERVER_IMAGE
            # hostNetwork Pods share the node hostname under containerd. Use the workload's name.
            # shellcheck disable=SC2016
            command='mkdir -p /tmp/www/cgi-bin && printf "%s\n" "$2" >/tmp/www/id &&
                printf "%s\n" "#!/bin/sh" "$3" >/tmp/www/cgi-bin/ip && chmod +x /tmp/www/cgi-bin/ip &&
                if [ "$1" = 8081 ]; then httpd -p 8083 -h /tmp/www || exit; fi;
                exec httpd -f -p "$1" -h /tmp/www'
            ports=$(jq -cn --argjson port "$port" '[{name:"web",containerPort:$port}]')
            readiness=$(jq -cn --arg port "$port" '{exec:{command:["wget","-qO-","http://127.0.0.1:"+$port+"/id"]}}')
            if [[ $kind == host ]]; then net=true; fi
            ;;
        client) image=$E2E_CLIENT_IMAGE; command='exec sleep 86400' ;;
        first)
            image=$E2E_CLIENT_IMAGE
            # $1 is the target URL inside the startup-probe container.
            # shellcheck disable=SC2016
            command='i=0; while :; do
                rc=0; t=$(curl --noproxy "*" -fsS -o /dev/null -w "%{time_connect}" --connect-timeout 1 --max-time 2 "$1" 2>/dev/null) || rc=$?;
                printf "result:%s:%s\n" "$rc" "$t"; i=$((i+1));
                [ "$i" != "${2:-0}" ] || exit 0; sleep 0.2;
            done'
            ;;
        *) fail "未知工作负载类型：$kind" ;;
    esac
    k -n "$ns" create --dry-run=client -f "$repo/test/e2e/manifests/pod.yaml" -o json |
        jq --arg pod "$pod" --arg ns "$ns" --arg node "$node" --arg role "$role" --arg image "$image" --arg kind "$kind" \
            --arg command "$command" --arg target "${target:-$port}" --arg cgi "$peer_cgi" --argjson host "$net" \
            --argjson labels "$test_labels" --argjson ports "$ports" --argjson probe "$readiness" '
            .metadata |= (.name = $pod | .namespace = $ns | .labels = ($labels + {role:$role,"xnet.io/pod":$pod})) |
            .spec.hostNetwork = $host |
            .spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms =
                [{matchFields:[{key:"metadata.name",operator:"In",values:[$node]}]}] |
            .spec.containers[0] |= (.image = $image | .imagePullPolicy = "IfNotPresent" | .command = ["sh","-ec",$command,"--",$target] |
                .ports = $ports | if $probe == null then . else .readinessProbe = $probe | .command += [$pod,$cgi] end) |
            if $kind == "first" then .spec.initContainers = [(.spec.containers[0] | .name = "init-probe" | .command += ["3"])] else . end' | k -n "$ns" create -f -
}

wait_pod_ready() {
    local ns=$1 pod=$2 node=$3
    await 120 "$ns/$pod Ready" pod_ready "$ns" "$pod" "$node"
}

create_pod() {
    submit_pod "$@"
    wait_pod_ready "$1" "$2" "$3"
}

# Curl's own status is logged in-band. An exec, DNS, HTTP or refusal error must not count as policy blocking.
request() {
    local ns=$1 pod=$2 url=$3 expected=$4 output rc=0 dir=$work
    # shellcheck disable=SC2016
    k -n "$ns" exec "$pod" -- sh -c '
        response=$(mktemp /tmp/xnet-response.XXXXXXXX) || exit 1
        trap "rm -f -- \"\$response\"" EXIT
        rc=0
        timing=$(curl --noproxy "*" --connect-timeout 1 --max-time 3 -fsS -o "$response" -w "%{time_connect}" "$1") || rc=$?
        printf "%s:%s\n" "$rc" "$timing"
        if [ "$rc" -eq 0 ]; then cat "$response"; fi
    ' -- "$url" >"$dir/request-output.log" 2>"$dir/request-error.log" || rc=$?
    output=$(<"$dir/request-output.log")
    if (( rc != 0 )); then
        cat "$dir/request-error.log" >&2
        printf 'kubectl exec rc=%s, curl rc:time=%s\n' "$rc" "${output%%$'\n'*}" >&2
        return 1
    fi
    if [[ $expected == drop ]]; then
        [[ $output == 28:0.000000 ]] || { cat "$dir/request-error.log" >&2; printf '预期 TCP 建连超时，实际 rc:time=%s\n' "${output%%$'\n'*}" >&2; return 1; }
    elif [[ ${output%%$'\n'*} != 0:* || ${output#*$'\n'} != "$expected" ]]; then
        cat "$dir/request-error.log" >&2
        printf '预期后端 %s，实际 rc/响应：%s\n' "$expected" "$output" >&2
        return 1
    fi
}

expect_http() {
    local ns=$1 pod=$2 url=$3 expected=$4
    await 30 "$ns/$pod HTTP $url → $expected" request "$ns" "$pod" "$url" "$expected"
    if [[ $expected == drop ]]; then
        for _ in {1..3}; do request "$ns" "$pod" "$url" drop || fail "$ns/$pod → $url 未持续阻断"; done
    fi
}

create_service() {
    local name=$1 selector=$2
    jq -cn --arg ns "$test_ns" --arg name "$name" --argjson selector "$selector" --argjson labels "$test_labels" '
        {apiVersion:"v1",kind:"Service",metadata:{name:$name,namespace:$ns,labels:$labels},
         spec:{selector:($selector + {"xnet.io/test-run":$labels["xnet.io/test-run"]}),
               ports:[{name:"http",port:8080,targetPort:"web"}]}}' | k -n "$test_ns" create -f -
}

endpoint_names() {
    k -n "$test_ns" get endpointslices -l "kubernetes.io/service-name=$1" -o json |
        jq -cer '[.items[].endpoints[]? | select(.conditions.ready == true) | .targetRef.name] | unique'
}

endpoints_are() {
    local result
    result=$(endpoint_names "$1") || return 1
    [[ $result == "$2" ]] || { printf 'EndpointSlice %s: 预期 %s，实际 %s\n' "$1" "$2" "$result" >&2; return 1; }
}

apply_policy() {
    local ns=$1 name=$2 spec=$3
    jq -cn --arg ns "$ns" --arg name "$name" --argjson labels "$test_labels" --argjson spec "$spec" '
        {apiVersion:"networking.k8s.io/v1",kind:"NetworkPolicy",metadata:{name:$name,namespace:$ns,labels:$labels},spec:$spec}' |
        k -n "$ns" apply -f -
}

clear_policies() { k -n "$test_ns" delete networkpolicy -l "xnet.io/test-run=$run_id" --timeout=90s; }

agent_on() {
    local node=$1
    k -n "$NAMESPACE" get pods -l app=xnet --field-selector "spec.nodeName=$node" -o json |
        jq -ec --arg uid "$ds_uid" '[.items[] | select(.metadata.deletionTimestamp == null and
            any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true) and
            any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | select(length == 1) | .[0]'
}
