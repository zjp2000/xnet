#!/usr/bin/env bash
set -euo pipefail

fail() { printf 'E2E: %s\n' "$*" >&2; exit 1; }
k() { kubectl --context="$K8S_CONTEXT" --request-timeout=15s "$@"; }

await() {
    local seconds=$1 what=$2 deadline
    shift 2
    deadline=$((SECONDS + seconds))
    while ! "$@" >"$work/last-attempt.log" 2>&1; do
        if (( SECONDS >= deadline )); then
            tail -n 15 "$work/last-attempt.log" >&2
            fail "等待 $what 超时（${seconds}s）"
        fi
        sleep 0.25
    done
}

labels() { jq -cn --arg id "$run_id" '{"app.kubernetes.io/managed-by":"xnet-e2e","xnet.io/test-run":$id}'; }

create_namespace() {
    jq -cn --arg ns "$1" --argjson labels "$test_labels" \
        '{apiVersion:"v1",kind:"Namespace",metadata:{name:$ns,labels:$labels}}' | k create -f -
    created_namespaces+=("$1")
}

pod_ready() {
    k -n "$1" get pod "$2" -o json | jq -e 'any(.status.conditions[]?; .type == "Ready" and .status == "True")'
}

pod_ip() { k -n "$1" get pod "$2" -o json | jq -er '.status.podIP'; }

create_pod() {
    local ns=$1 pod=$2 node=$3 role=$4 kind=$5 target=${6:-} port=${7:-8081}
    local image command net=false ports='[]' readiness='null'
    case $kind in
        server|host)
            image=$E2E_SERVER_IMAGE
            # $1 is bound inside the server container, not on the test runner.
            # shellcheck disable=SC2016
            command='mkdir -p /tmp/www && hostname >/tmp/www/id &&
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
            command='while :; do
                rc=0; t=$(curl --noproxy "*" -fsS -o /dev/null -w "%{time_connect}" --connect-timeout 1 --max-time 2 "$1" 2>/dev/null) || rc=$?;
                printf "result:%s:%s\n" "$rc" "$t"; sleep 0.2;
            done'
            ;;
        *) fail "未知工作负载类型：$kind" ;;
    esac
    k -n "$ns" create --dry-run=client -f "$repo/test/e2e/manifests/pod.yaml" -o json |
        jq --arg pod "$pod" --arg ns "$ns" --arg node "$node" --arg role "$role" --arg image "$image" \
            --arg command "$command" --arg target "${target:-$port}" --argjson host "$net" \
            --argjson labels "$test_labels" --argjson ports "$ports" --argjson probe "$readiness" '
            .metadata |= (.name = $pod | .namespace = $ns | .labels = ($labels + {role:$role,"xnet.io/pod":$pod})) |
            .spec.hostNetwork = $host |
            .spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms =
                [{matchFields:[{key:"metadata.name",operator:"In",values:[$node]}]}] |
            .spec.containers[0] |= (.image = $image | .command = ["sh","-ec",$command,"--",$target] |
                .ports = $ports | if $probe == null then . else .readinessProbe = $probe end)' | k -n "$ns" create -f -
    await 120 "$ns/$pod Ready" pod_ready "$ns" "$pod"
    k -n "$ns" get pod "$pod" -o json | jq -e --arg node "$node" '.spec.nodeName == $node' >/dev/null
}

# Curl's own status is logged in-band. An exec, DNS, HTTP or refusal error must not count as policy blocking.
request() {
    local ns=$1 pod=$2 url=$3 expected=$4 output
    # The remote shell expands $1 and curl's result on the test Pod.
    # shellcheck disable=SC2016
    output=$(k -n "$ns" exec "$pod" -- sh -c '
        rc=0
        timing=$(curl --noproxy "*" --connect-timeout 1 --max-time 3 -fsS -o /tmp/xnet-response -w "%{time_connect}" "$1") || rc=$?
        printf "%s:%s\n" "$rc" "$timing"
        if [ "$rc" -eq 0 ]; then cat /tmp/xnet-response; fi
    ' -- "$url") || return 1
    if [[ $expected == drop ]]; then
        [[ $output == 28:0.000000 ]] || { printf '预期 TCP 建连超时，实际 rc:time=%s\n' "${output%%$'\n'*}" >&2; return 1; }
    elif [[ ${output%%$'\n'*} != 0:* || ${output#*$'\n'} != "$expected" ]]; then
        printf '预期后端 %s，实际 rc/响应：%s\n' "$expected" "$output" >&2
        return 1
    fi
}

expect_http() {
    local ns=$1 pod=$2 url=$3 expected=$4
    await 30 "$ns/$pod HTTP → $expected" request "$ns" "$pod" "$url" "$expected"
    if [[ $expected == drop ]]; then
        for _ in {1..3}; do request "$ns" "$pod" "$url" drop; done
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
    result=$(endpoint_names "$1") && [[ $result == "$2" ]]
}

apply_policy() {
    local ns=$1 name=$2 spec=$3
    jq -cn --arg ns "$ns" --arg name "$name" --argjson labels "$test_labels" --argjson spec "$spec" '
        {apiVersion:"networking.k8s.io/v1",kind:"NetworkPolicy",metadata:{name:$name,namespace:$ns,labels:$labels},spec:$spec}' |
        k -n "$ns" apply -f -
}

clear_policies() { k -n "$test_ns" delete networkpolicy -l "xnet.io/test-run=$run_id" --wait=false; }

agent_on() {
    local node=$1
    k -n "$NAMESPACE" get pods -l app=xnet --field-selector "spec.nodeName=$node" -o json |
        jq -ec --arg uid "$ds_uid" '[.items[] | select(.metadata.deletionTimestamp == null and
            any(.metadata.ownerReferences[]?; .uid == $uid and .controller == true) and
            any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | select(length == 1) | .[0]'
}
