# 用三个 Pod 验证 NetworkPolicy

[项目首页](../../README.md) · [策略编译过程](../../docs/network-policy.md) · [排查策略](../../docs/troubleshooting.md#策略与登记)

实验让两个客户端访问同一个 HTTP 服务。`client` 将获得访问权限，`other` 始终作为对照。全程请求 Web 的 Pod IP，每次启动新的 wget，排除 DNS、Service 和连接复用的影响。

## 预期结果

| 已应用的策略，逐行累加 | client → web:8080 | other → web:8080 | 原因 |
| --- | --- | --- | --- |
| 无 | xnet-ok | xnet-ok | 验证应用与网络基线 |
| default-deny | 拒绝 | 拒绝 | web 入站和 client 出站均被隔离 |
| allow-ingress | 拒绝 | 拒绝 | web 允许 client，但 client 仍不能发出请求 |
| allow-egress | xnet-ok | 拒绝 | client 出站与 web 入站检查都通过，other 未获 web 入站许可 |

## 准备环境

使用开启策略的专用 XNet 测试集群。可按[快速体验](../../README.md#快速体验)保留 kind 环境，先按脚本输出设置专用 `KUBECONFIG`。在仓库根目录、同一 Bash 会话中执行。先确认上下文确实指向测试集群。

```bash
CTX=$(kubectl config current-context)
printf 'Context = %s\n' "$CTX"
kubectl --context="$CTX" get nodes -o wide
```

创建独立 Namespace。**如果名称已存在就停下，换一个未使用的名字**，避免误改已有策略或误删其他工作负载。不要对整个目录运行 `apply`，其他示例会叠加放行规则。

```bash
NS=xnet-demo
DIR=examples/network-policy
kubectl --context="$CTX" create namespace "$NS"
```

```bash
demo_kubectl() {
  kubectl --context="$CTX" -n "$NS" "$@"
}
demo_kubectl apply -f "$DIR/workloads.yaml"
demo_kubectl wait --for=condition=Ready pod/web pod/client pod/other --timeout=120s
demo_kubectl get pods -o wide --show-labels
WEB_IP=$(demo_kubectl get pod web -o jsonpath='{.status.podIP}')
probe_web() {
  for source_pod in client other; do
    printf '%s -> %s:8080\n' "$source_pod" "$WEB_IP"
    demo_kubectl exec "$source_pod" -- wget -T 3 -O - "http://$WEB_IP:8080/" || echo "请求未成功，请检查上方错误"
  done
}
probe_web
```

[工作负载](workloads.yaml)使用非特权 BusyBox，web 声明名为 `http` 的 TCP 8080 端口。两个客户端都应收到 `xnet-ok`。若没有，先查看 `demo_kubectl describe pod web` 和 `demo_kubectl logs web`。Pod Ready 只说明容器状态，基线必须以实际 HTTP 响应为准。

## 逐步验证

每次应用后等控制器完成协调，再运行 `probe_web`。若结果仍是上一步，隔几秒重新探测，并在进入下一步前核对上表。策略拒绝通常表现为超时。kubectl 鉴权失败、容器不存在、镜像错误或进程未监听均不能证明隔离成功。

### 1. 隔离两个角色

```bash
demo_kubectl apply -f "$DIR/default-deny.yaml"
probe_web
```

[默认隔离](default-deny.yaml)只选中 client 和 web。other 自身仍可出站，但 web 不接受它的请求。

### 2. 只打开目标入站

```bash
demo_kubectl apply -f "$DIR/allow-ingress.yaml"
probe_web
```

[入站规则](allow-ingress.yaml)选择 web，允许同 Namespace 中带 `role=client` 的来源访问 TCP 8080。此时 client 仍应超时。

### 3. 再打开源端出站

```bash
demo_kubectl apply -f "$DIR/allow-egress.yaml"
demo_kubectl get networkpolicy
probe_web
```

[出站文件](allow-egress.yaml)包含两条策略，分别允许访问 web 和匹配指定标签的 CoreDNS。此时应有四个策略对象。client 收到 `xnet-ok`，other 仍然超时。重建 web 后需重新读取 `WEB_IP`。

### 4. 可选，改用命名端口

```bash
demo_kubectl delete networkpolicy client-to-web-numeric
probe_web
```

先确认 client 又被阻断，再应用[命名端口](named-port.yaml)。若保留数字端口规则，就无法区分哪条规则放行了请求。

```bash
demo_kubectl apply -f "$DIR/named-port.yaml"
probe_web
```

client 应重新收到 `xnet-ok`。其余示例适合单独验证。[联合选择器](namespace-selector.yaml)要求来源 Namespace 带 `access=trusted` 且来源 Pod 带 `role=client`，目标声明 `http` 端口。测试时去掉其他会放行相同请求的策略。[地址段示例](ip-block.yaml)允许 TCP 443 到 `192.0.2.0/24`，排除 `192.0.2.128/25`，需自备可路由的测试服务。

## 清理

只删除本次亲自创建的 Namespace。若保留了 kind 集群，再按[测试脚本输出](../../docs/development.md#kind-e2e)清理该次集群和临时资源。

```bash
kubectl --context="$CTX" delete namespace "$NS"
```
