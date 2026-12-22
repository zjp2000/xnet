#!/usr/bin/env bash
set -euo pipefail
: "${K8S_CONTEXT:?请显式设置 K8S_CONTEXT}"
if ! kubectl config get-contexts -o name -- "$K8S_CONTEXT" | grep -Fx -- "$K8S_CONTEXT" >/dev/null; then
    printf '找不到 Context：%s\n' "$K8S_CONTEXT" >&2
    exit 1
fi
scope=(--kube-context "$K8S_CONTEXT" --namespace "$NAMESPACE")
case $1 in
    deploy)
        : "${IMAGE:?请显式设置 IMAGE}"
        case $NETWORK_POLICY in
            true|false) ;;
            *) echo 'NETWORK_POLICY 必须为 true 或 false' >&2; exit 1 ;;
        esac
        if [[ ! $HELM_RELEASE =~ ^[a-z0-9][a-z0-9.-]*$ ]]; then
            echo 'HELM_RELEASE 必须是有效的 Helm Release 名称' >&2
            exit 1
        fi
        releases=$(helm list "${scope[@]}" --all -o json --filter "^${HELM_RELEASE//./\\.}$")
        exists=$(jq -er --arg name "$HELM_RELEASE" 'any(.[]; .name == $name) | tostring' <<<"$releases")
        if [[ $exists == true ]]; then
            current=$(helm get values "$HELM_RELEASE" "${scope[@]}" --all -o json | jq -er '.networkPolicy.enabled | tostring')
            if [[ $current != "$NETWORK_POLICY" ]]; then
                echo '拒绝切换现有 Release 的策略模式；请先按 docs/network-policy.md 停止业务 Pod 并安全卸载。' >&2
                exit 1
            fi
        fi
        values=$(jq -cn --arg image "$IMAGE" --arg iface "$MASTER_INTERFACE" --argjson policy "$NETWORK_POLICY" \
            '{image:$image, masterInterface:$iface, networkPolicy:{enabled:$policy}}')
        printf '%s\n' "$values" | helm upgrade --install "$HELM_RELEASE" ./charts/xnet "${scope[@]}" \
            --values - --wait --timeout "$HELM_TIMEOUT"
        kubectl --context "$K8S_CONTEXT" --namespace "$NAMESPACE" rollout status daemonset/kube-xnet-ds --timeout "$HELM_TIMEOUT"
        ;;
    uninstall)
        echo '请确认已停止依赖 XNet 的 Pod 并完成 CNI DEL；策略停用步骤见 docs/network-policy.md。' >&2
        helm uninstall "$HELM_RELEASE" "${scope[@]}" --cascade foreground --wait --timeout "$HELM_TIMEOUT"
        ;;
    *) exit 2 ;;
esac
