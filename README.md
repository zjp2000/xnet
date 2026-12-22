# XNet

XNet 是一个基于 **IPvLAN L3S** 的 Kubernetes CNI 网络插件。它用 Host-GW 路由实现无隧道的跨节点 Pod 通信，用 iptables 做必要的 SNAT，并在宿主机和 Pod 网络命名空间内用 nftables 执行 IPv4 NetworkPolicy。

项目处于实验阶段。**Kubernetes 模式默认开启 NetworkPolicy**；没有被策略选中的 Pod 并不因此被默认拒绝。Standalone 仅配置本机数据面，默认关闭策略，也不允许开启。

## 核心特性

- 只使用 IPvLAN L3S；Pod 地址由标准 `host-local` 插件从本节点 PodCIDR 分配。
- 监听 Node，按 NodeCIDR 和节点 IPv4 InternalIP 增量协调 Host-GW 路由。
- 支持经父接口出站的 SNAT，以及本地 ClusterIP 后端的回流 SNAT；Service DNAT 仍由 kube-proxy 完成。
- 策略启用时，CNI 等到宿主机和 Pod 两侧的规则安装成功才完成 ADD。
- 策略更新尽量只修改受影响的 nftables 对象；定期检查并修复规则漂移。
- CNI 支持 ADD 后续失败时回滚、幂等 DEL；Agent 重启后从 API 和本地登记恢复状态。

## 系统架构

```mermaid
flowchart LR
    K8s["Kubernetes API：Node / Pod / Namespace / NetworkPolicy"] --> Agent[xnetd]
    Agent --> Config["/run/xnet/subnet.json"]
    Kubelet["kubelet / CRI"] --> CNI["xnet CNI"]
    Config --> CNI
    CNI --> Plugins["标准 IPvLAN / host-local 插件"]
    Plugins --> Pod["Pod netns：IPvLAN L3S"]
    CNI --> Registry["Endpoint 登记与 ready 确认"]
    Registry <--> Agent
    Agent --> Host["节点：IPvLAN / Host-GW / iptables"]
    Agent --> NFT["宿主机与 Pod 的 nftables 规则"]
```

## 部署前

- 使用专用的 IPv4 Linux kubeadm 测试集群；Node 已分配 `spec.podCIDR`，`kube-system/kubeadm-config` 提供 Pod 和 Service 网段。
- 节点的 IPv4 InternalIP 必须能经其他节点的父接口直接到达，节点 PodCIDR 互不重叠。XNet 不做隧道或路由传播。
- 节点需支持 IPvLAN L3S、conntrack、iptables NAT；启用策略还需支持 nftables 与 `setns`。kube-proxy 使用 iptables 模式，需核对容器内外 iptables 后端，并预先在节点启用 IPv4 转发（`net.ipv4.ip_forward=1`）。
- 在每个节点的 `/opt/cni/bin` 预装标准 `ipvlan`、`host-local`、`portmap`。XNet 安装自己的 CNI 二进制和配置，不安装这些委托插件。
- 不能与其他主 CNI 混用。启用策略时，CRI 必须传递 Pod 身份并将 Pod netns 放在 `/run/netns`（或通过 Chart 以相同绝对路径挂载）；所有通过 XNet 接入的容器（包括集群插件）均须满足[安全要求](docs/network-policy.md#权限和安全要求)。

## 快速部署

**Helm Chart 是唯一维护的 Kubernetes 部署配置。** 先准备所有节点都能拉取、架构匹配的镜像；镜像拉取策略为 `IfNotPresent`，不要复用标签。

```bash
make image IMAGE=registry.example.com/xnet:dev
make push  IMAGE=registry.example.com/xnet:dev

helm install xnet ./charts/xnet \
  --kube-context xnet-test \
  --namespace kube-system \
  --set-string image=registry.example.com/xnet:dev \
  --set-string masterInterface=ens192 \
  --wait --timeout 5m
```

新安装只使用基础数据面时，附加 `--set networkPolicy.enabled=false`。也可以用 Makefile 执行安装或升级；它会检查目标 Context 和现有 Release 的策略状态，不构建或推送镜像：

```bash
make deploy K8S_CONTEXT=xnet-test IMAGE=registry.example.com/xnet:dev MASTER_INTERFACE=ens192
```

**不要在已有 Pod 上滚动切换策略模式。** 需要切换或卸载时，先停止调度、回收使用 XNet 的 Pod 并确认 CNI DEL 完成，再按[安全停用步骤](docs/network-policy.md#安全停用步骤)操作。

## 功能验证

```bash
kubectl --context=xnet-test -n kube-system rollout status ds/kube-xnet-ds --timeout=5m
kubectl --context=xnet-test -n kube-system logs ds/kube-xnet-ds -c kube-xnet --tail=50
```

## 开发与测试

```bash
make check              # 非特权基础检查
make check-helm
make test-race
make test-integration   # Linux、Root、netns
make test-e2e           # 自动创建、测试并销毁独立 kind 集群
```

| 层级 | 命令 | 环境 |
| --- | --- | --- |
| Unit | `make test` / `make test-race` | Go |
| Integration | `make test-integration` | Linux、Root、标准 CNI 插件 |
| E2E | `make test-e2e` | Linux、Docker、kind、kubectl、Helm、jq、curl、Python 3 |

E2E 禁用 kind 默认 CNI，创建一个 control-plane 和两个 Worker，构建当前源码镜像并通过 Helm 部署 XNet（启用 NetworkPolicy）。默认执行 Pod 连通性、SNAT、Service、NetworkPolicy 和 Agent 重启恢复测试。

```bash
make test-e2e SUITE=connectivity
make test-e2e SUITE=service
make test-e2e SUITE=policy
make test-e2e SUITE=lifecycle
make test-e2e KEEP_CLUSTER=1   # 保留集群和独立 kubeconfig 排查
```

测试成功后自动清理本次测试产物。测试失败、中断或资源清理失败时，诊断信息保存在 `artifacts/` 下。可在测试结束后通过 `make clean-artifacts` 清理历史测试产物。

`make check` 不修改网络或访问集群。详细依赖、已验证环境及清理方式见[开发与测试指南](docs/development.md)。

## 已知限制

- 仅 IPv4 单栈；不支持在不相邻的 underlay 上做 Host-GW，不提供自研 IPAM 或 kube-proxy 替代方案。
- 策略只覆盖经 XNet 管理的 IPv4 Pod 接口，不覆盖 `hostNetwork` 和额外网卡。本节点流量有 Kubernetes 节点例外，不能用作宿主机防火墙。
- 出口 SNAT 仅覆盖从指定父接口出站的流量；本节点 PodCIDR 变化前应先排空节点。
- CNI `CHECK` 目前不校验网络状态，不实现 CNI 1.1 的 `GC` 和 `STATUS`。

## 技术文档

- [系统架构与状态管理](docs/architecture.md)
- [IPvLAN L3S 数据面、Service 与排障](docs/datapath.md)
- [NetworkPolicy 语义、权限与安全停用](docs/network-policy.md)
- [开发、测试、构建与部署](docs/development.md)
- [NetworkPolicy 示例](examples/network-policy/)

## License

[Apache License 2.0](LICENSE)。
