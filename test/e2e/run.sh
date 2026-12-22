#!/usr/bin/env bash
set -euo pipefail

repo=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)
cd -- "$repo/test/e2e"
declare -A node_ids=() node_ips=()
source ./lib.sh
source ./setup.sh
source ./cleanup.sh
source ./diagnostics.sh
source ./connectivity.sh
source ./service.sh
source ./policy.sh
source ./lifecycle.sh

init_context() {
    suite=${SUITE:-all}
    keep=${KEEP_CLUSTER:-0}
    kind=${KIND:-kind}
    node_image=${KIND_NODE_IMAGE:-kindest/node:v1.35.8}
    E2E_SERVER_IMAGE=${E2E_SERVER_IMAGE:-docker.io/library/busybox:1.37.0}
    E2E_CLIENT_IMAGE=${E2E_CLIENT_IMAGE:-docker.io/curlimages/curl:8.12.1}
    NAMESPACE=kube-system
    run_id=$(< /proc/sys/kernel/random/uuid)
    run_id=${run_id//-/}
    run_id=${run_id:0:12}
    cluster_name=xnet-e2e-$run_id
    kind_context=kind-$cluster_name
    test_ns=$cluster_name
    peer_ns=$test_ns-peer
    e2e_image=xnet:e2e-$run_id
    echo_name=$cluster_name-echo
    workers=("$cluster_name-worker" "$cluster_name-worker2")
    node_a=${workers[0]}; node_b=${workers[1]}
    nodes=("$cluster_name-control-plane" "${workers[@]}")
    owned_ids=()
    work=$(mktemp -d -t xnet-e2e.XXXXXXXX)
    chmod 700 "$work"
    export KUBECONFIG="$work/kubeconfig" KUBECTL_KUBERC=false KIND_EXPERIMENTAL_PROVIDER=docker
    unset KIND_EXPERIMENTAL_DOCKER_NETWORK
    local parent=$repo/artifacts/e2e dir
    dir=$parent/$(date -u +%Y%m%dT%H%M%S)-$run_id
    if [[ -L $repo/artifacts || -L $parent ]] || ! mkdir -p -- "$parent" || ! mkdir -- "$dir"; then
        fail '无法创建诊断目录，请检查 artifacts/e2e 的权限及符号链接'
    fi
    artifacts=$dir
    artifacts_id=$(stat -c '%d:%i' -- "$artifacts")
    exec 3>&1 4>&2
    exec > >(
        trap '' INT TERM HUP
        # Keep reading if tee exits early so the broken log pipe cannot kill the runner.
        tee "$artifacts/run.log" || { log_rc=$?; cat >/dev/null; exit "$log_rc"; }
    ) 2>&1
    log_pid=$!
    printf '[E2E] Run ID: %s\n[E2E] Suite: %s\n' "$run_id" "$suite"
}

run_suites() {
    local name selected=("$suite")
    if [[ $suite == all ]]; then selected=(connectivity service policy lifecycle); fi
    for name in "${selected[@]}"; do
        stage "Running $name tests"
        refresh_endpoints
        "$name"
    done
}

main() {
    umask 077
    work='' artifacts='' artifacts_id='' log_pid='' command_pid='' cluster_attempted=0 nodes_recorded=0 image_attempted=0 image_id='' echo_attempted=0
    owned_ids=()
    phase=initialization
    keep=0
    trap finish EXIT
    trap 'interrupt 130' INT
    trap 'interrupt 143' TERM
    trap 'interrupt 129' HUP
    trap 'printf "[FAIL] %s (line %s)\n" "$phase" "$LINENO" >&2' ERR
    init_context
    validate_options "$@"
    check_dependencies
    test_labels=$(labels)
    build_xnet_image
    prepare_test_images
    create_cluster
    wait_for_apiserver
    prepare_nodes
    load_images
    deploy_xnet
    wait_for_xnet
    wait_for_nodes
    wait_for_coredns
    verify_cluster
    setup_test_resources
    run_suites
}

main "$@"
