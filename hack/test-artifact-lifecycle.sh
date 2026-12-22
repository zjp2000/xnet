#!/usr/bin/env bash
# Inputs and mocks are consumed by the sourced EXIT handlers.
# shellcheck disable=SC2034,SC2317
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
lab=$(mktemp -d)
trap 'rm -rf -- "$lab"' EXIT

verify_e2e() {
    local scenario=$1 expected=$2 cleanup_exit=${3:-0} rc
    local base=$lab/e2e-$scenario dir=$lab/e2e-$scenario/artifacts/e2e/stamp-current out=$lab/e2e-$scenario.log
    mkdir -p -- "$dir" "${dir%/*}/stamp-history"
    touch "${dir%/*}/stamp-history/run.log"
    set +e
    (
        # shellcheck source=/dev/null
        source ./test/e2e/lib/cleanup.sh
        repo=$base artifacts=$dir run_id=current cluster_name=mock suite=all phase=testing work=$base/work
        artifacts_id=$(stat -c '%d:%i' -- "$artifacts")
        cluster_attempted=1 nodes_recorded=1 echo_attempted=0 image_attempted=0 keep=0
        owned_ids=(node-id)
        mkdir -- "$work"
        if [[ $scenario == keep ]]; then
            keep=1 kind=kind KUBECONFIG=$work/kubeconfig e2e_image=xnet:e2e-mock
            touch "$KUBECONFIG"
        fi
        collect() { touch "$artifacts/collected"; }
        remove_container() {
            if [[ $scenario == test || $scenario == both ]]; then [[ -f $artifacts/collected ]] || return 1; fi
            [[ $scenario != keep && $cleanup_exit == 0 ]]
        }
        rm() {
            if [[ $scenario == remove && $PWD == "${artifacts%/*}" ]]; then return 1; fi
            command rm "$@"
        }
        exec 3>&1 4>&2
        exec > >(tee "$artifacts/run.log"; [[ -d $artifacts && $scenario != tee ]]) 2>&1
        log_pid=$!
        trap finish EXIT
        echo 'test output'
        case $scenario in test|both) exit 23 ;; esac
    ) >"$out" 2>&1
    rc=$?
    set -e
    [[ $rc == "$expected" && -f ${dir%/*}/stamp-history/run.log ]]
    if [[ $scenario == keep ]]; then
        [[ -f $base/work/kubeconfig ]]
        grep -Fxq "[E2E] Kubeconfig: $base/work/kubeconfig" "$out"
    else
        [[ ! -e $base/work ]]
    fi
    if (( rc == 0 )); then
        [[ ! -e $dir ]]
        grep -q '^\[PASS\]' "$out"
        if grep -Fq "$dir" "$out"; then return 1; fi
    else
        grep -qx "exit=$expected" "$dir/summary.txt"
        grep -qx "cleanup_exit=$cleanup_exit" "$dir/summary.txt"
        grep -qx 'test output' "$dir/run.log"
        [[ $(grep -Fc "[E2E] Artifacts: $dir" "$out") == 1 ]]
        if grep -q '^\[PASS\]' "$out"; then return 1; fi
    fi
}

verify_integration() {
    local scenario=$1 expected=$2 rc base=$lab/integration-$1
    mkdir -p -- "$base/artifacts/integration/history" "$base/work"
    touch "$base/artifacts/integration/history/run.log" "$base/work/test.log"
    set +e
    (
        # shellcheck source=/dev/null
        source ./test/integration/lib/common.sh
        unset SUDO_UID SUDO_GID
        repo=$base work=$base/work suite=mock name=xnet-mock
        pids=() namespaces=()
        rm() {
            command rm -rf -- "$work"
            [[ $scenario != cleanup && $scenario != both ]]
        }
        trap cleanup EXIT
        case $scenario in test|both) exit 23 ;; esac
    ) >"$base/output" 2>&1
    rc=$?
    set -e
    [[ $rc == "$expected" && -f $base/artifacts/integration/history/run.log ]]
    local runs=("$base/artifacts/integration/"*-xnet-mock/mock)
    if (( rc == 0 )); then
        [[ ! -e ${runs[0]} ]]
    else
        [[ ${#runs[@]} == 1 && -f ${runs[0]}/ipam-cache-endpoints.txt ]]
        if [[ $scenario == test || $scenario == both ]]; then [[ -f ${runs[0]}/test.log ]]; fi
        if [[ $scenario == cleanup || $scenario == both ]]; then grep -q 'IPAM' "${runs[0]}/cleanup.log"; fi
    fi
}

verify_e2e_init() {
    local base=$lab/e2e-init out=$lab/e2e-init.log
    mkdir -p -- "$base/test" "$base/tmp"
    cp -R -- test/e2e "$base/test/"
    ln -s -- "$base/tmp" "$base/artifacts"

    # Invalid options must fail before even checking the artifact path.
    if SUITE=../bad KEEP_CLUSTER=0 bash "$base/test/e2e/run.sh" >"$out" 2>&1; then return 1; fi
    grep -Fq '未知套件：../bad' "$out"
    # Once initialization creates a work directory, an error must clean it up.
    if TMPDIR=$base/tmp SUITE=all KEEP_CLUSTER=0 bash "$base/test/e2e/run.sh" >"$out" 2>&1; then return 1; fi
    grep -Fq '无法创建诊断目录' "$out"
    [[ -L $base/artifacts && -z $(ls -A -- "$base/tmp") ]]
}

verify_e2e_init
verify_e2e success 0
verify_e2e keep 0
verify_e2e test 23
verify_e2e cleanup 1 1
verify_e2e both 23 1
verify_e2e tee 1
verify_e2e remove 1
verify_integration success 0
verify_integration test 23
verify_integration cleanup 1
verify_integration both 23
printf '通过：测试产物生命周期模拟检查\n'
