#!/usr/bin/env bash
set -euo pipefail

stop_command() {
    if [[ -n $command_pid ]]; then
        kill -TERM "$command_pid" 2>/dev/null || true
        wait "$command_pid" || true
        command_pid=''
    fi
}

interrupt() {
    local rc=$1
    # Defer only until the newly launched worker PID is registered.
    if (( ${starting_probe:-0} )); then pending_signal=$rc; return; fi
    trap '' INT TERM HUP
    stop_command
    exit "$rc"
}

stop_policy_probes() {
    local pid
    for pid in "${policy_pids[@]}"; do kill -TERM "$pid" 2>/dev/null || true; done
    for pid in "${policy_pids[@]}"; do wait "$pid" || true; done
    policy_pids=()
}

remove_container() {
    local id=$1 remaining
    if timeout -k 5s 90s docker rm -fv "$id"; then return 0; fi
    # An external deletion is harmless; do not fall back to deleting by name.
    remaining=$(timeout 15s docker ps -aq --no-trunc) || return 1
    ! grep -Fxq -- "$id" <<<"$remaining"
}

remove_image() {
    local current
    current=$(timeout 15s docker image ls --no-trunc -q "$e2e_image") || return 1
    [[ -n $current ]] || return 0
    if [[ -n $image_id && $current != "$image_id" ]]; then
        printf '[FAIL] 镜像标签已被外部替换，不清理：%s\n' "$e2e_image" >&2
        return 1
    fi
    timeout -k 5s 90s docker image rm "$e2e_image"
}

retain_cluster() {
    printf '[E2E] Cluster retained\n[E2E] Cluster: %s\n[E2E] Kubeconfig: %s\n' "$cluster_name" "$KUBECONFIG"
    printf '  export KUBECONFIG=%q\n  kubectl get nodes\n  kubectl get pods -A\n  kubectl -n kube-system get ds kube-xnet-ds\n' "$KUBECONFIG"
    printf '  %q delete cluster --name %q --kubeconfig %q\n' "$kind" "$cluster_name" "$KUBECONFIG"
    if [[ -s $work/echo.cid ]]; then printf '  docker rm -fv %q\n' "$(<"$work/echo.cid")"; fi
    printf '  docker image rm %q\n  rm -rf -- %q\n' "$e2e_image" "$work"
}

current_artifacts() {
    [[ -n $artifacts_id && -d $artifacts && ${artifacts%/*} == "$repo/artifacts/e2e" &&
        $artifacts == *-"$run_id" && $(realpath -e -- "$artifacts") == "$artifacts" &&
        $(stat -c '%d:%i' -- "$artifacts") == "$artifacts_id" ]]
}

write_summary() {
    printf 'run=%s\ncluster=%s\nsuite=%s\nphase=%s\nexit=%s\ncleanup_exit=%s\n' \
        "$run_id" "$cluster_name" "$suite" "$phase" "$1" "$2" >"$artifacts/summary.txt"
}

finish() {
    local rc=$? cleanup_rc=0 id echo_ids='' wait_deadline=''
    trap - EXIT ERR
    trap '' INT TERM HUP
    set +e
    local cleanup_started=$SECONDS diagnostics_elapsed=0 diagnostics_started
    if (( ${timing:-0} )); then stage_elapsed; fi
    stop_policy_probes
    # A signal or partial create may have prevented the normal ownership snapshot.
    if (( cluster_attempted && ! nodes_recorded )); then record_nodes || cleanup_rc=1; fi
    if [[ -n $work && -f $work/kubeconfig ]]; then chmod 600 "$work/kubeconfig" || cleanup_rc=1; fi
    if (( rc != 0 )); then
        printf '[FAIL] %s (exit %s)\n' "$phase" "$rc" >&2
        if (( cluster_attempted )) && current_artifacts; then
            diagnostics_started=$SECONDS
            collect || printf '[E2E] 部分诊断信息未能采集\n' >&2
            diagnostics_elapsed=$((SECONDS - diagnostics_started))
            if (( ${timing:-0} )); then printf '[TIME] diagnostics=%ss\n' "$diagnostics_elapsed" >&2; fi
        fi
    fi
    if [[ $keep == 1 ]] && (( ${#owned_ids[@]} > 0 )); then
        retain_cluster
    else
        if (( cluster_attempted )); then
            printf '[E2E] Deleting kind cluster %s\n' "$cluster_name"
            # kind's Docker cluster consists of these containers and their anonymous volumes.
            # Delete recorded IDs rather than using a name that could now belong to a replacement cluster.
            for id in "${owned_ids[@]}"; do remove_container "$id" || cleanup_rc=1; done
        fi
        printf '[E2E] Cleaning temporary resources\n'
        if (( echo_attempted )); then
            if [[ -s $work/echo.cid ]]; then
                echo_ids=$(<"$work/echo.cid")
            else
                echo_ids=$(timeout 15s docker ps -aq --no-trunc --filter "label=xnet.io/test-run=$run_id" --filter "name=^/$echo_name\$") || cleanup_rc=1
            fi
            for id in $echo_ids; do remove_container "$id" || cleanup_rc=1; done
        fi
        if (( image_attempted )); then remove_image || cleanup_rc=1; fi
        if [[ -n $work ]]; then rm -rf -- "$work" || cleanup_rc=1; fi
    fi
    if (( cleanup_rc != 0 )); then
        printf '[FAIL] 清理失败，请检查本次资源：%s %s %s %s\n' "${cluster_name:-}" "${echo_name:-}" "${e2e_image:-}" "$work" >&2
        (( rc != 0 )) || rc=1
    fi
    if (( rc != 0 )) && current_artifacts; then write_summary "$rc" "$cleanup_rc"; fi
    if [[ -n $log_pid ]]; then
        exec 1>&3 2>&4 3>&- 4>&-
        if ! wait "$log_pid"; then
            printf '[FAIL] tee 日志进程异常退出\n' >&2
            (( rc != 0 )) || rc=1
            if current_artifacts; then write_summary "$rc" "$cleanup_rc"; fi
        fi
    fi

    if (( rc == 0 )); then
        # Resolve the parent before deleting by basename so a parent link cannot redirect rm.
        if (cd -P -- "$repo/artifacts/e2e" && [[ $PWD == "$repo/artifacts/e2e" ]] &&
            current_artifacts && rm -rf -- "${artifacts##*/}"); then
            printf '[PASS] XNet E2E (%s)\n' "$suite"
        else
            printf '[FAIL] 无法安全删除本次测试产物\n' >&2
            rc=1
            if current_artifacts; then
                write_summary "$rc" "$cleanup_rc"
            elif [[ -e $artifacts || -L $artifacts ]]; then
                printf '[E2E] 请检查残留路径：%s\n' "$artifacts" >&2
            fi
        fi
    fi
    if (( rc != 0 )) && current_artifacts; then printf '[E2E] Artifacts: %s\n' "$artifacts"; fi
    if (( ${timing:-0} )); then
        printf '[TIME] cleanup=%ss total=%ss exit=%s\n' \
            "$((SECONDS - cleanup_started - diagnostics_elapsed))" "$((SECONDS - run_started))" "$rc" >&2
    fi
    exit "$rc"
}
