#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

if [[ $# != 1 || ( $1 != deploy && $1 != uninstall ) ]]; then
    printf '用法：%s {deploy|uninstall}\n' "$0" >&2
    exit 2
fi

HELM_RELEASE=${HELM_RELEASE-xnet}
NAMESPACE=${NAMESPACE-kube-system}
MASTER_INTERFACE=${MASTER_INTERFACE-eth0}
NETWORK_POLICY=${NETWORK_POLICY-true}
HELM_TIMEOUT=${HELM_TIMEOUT-5m}

: "${K8S_CONTEXT:?请显式设置 K8S_CONTEXT}" "${NAMESPACE:?NAMESPACE 不能为空}" "${HELM_TIMEOUT:?HELM_TIMEOUT 不能为空}"
if [[ ! $HELM_RELEASE =~ ^[a-z0-9][a-z0-9.-]*$ ]]; then
    echo 'HELM_RELEASE 必须是有效的 Helm Release 名称' >&2
    exit 1
fi
if [[ $1 == deploy ]]; then
    : "${IMAGE:?请显式设置 IMAGE}" "${MASTER_INTERFACE:?MASTER_INTERFACE 不能为空}"
    case $NETWORK_POLICY in
        true|false) ;;
        *) echo 'NETWORK_POLICY 必须为 true 或 false' >&2; exit 1 ;;
    esac
fi

if ! kubectl config get-contexts -o name -- "$K8S_CONTEXT" | grep -Fx -- "$K8S_CONTEXT" >/dev/null; then
    printf '找不到 Context：%s\n' "$K8S_CONTEXT" >&2
    exit 1
fi
scope=(--kube-context "$K8S_CONTEXT" --namespace "$NAMESPACE")
case $1 in
    deploy)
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
        echo 'Helm 阶段完成。确认 Agent 停止后，仍须按 docs/network-policy.md 在每个目标节点运行 xnetd cleanup-routes 并单独清理策略表。' >&2
        ;;
esac
