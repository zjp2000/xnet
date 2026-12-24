# XNet

XNet 是一个基于 **IPvLAN L3S** 的 Kubernetes CNI 网络插件。它用 Host-GW 路由实现无隧道的跨节点 Pod 通信，用原生 nftables 做 SNAT，并在宿主机和 Pod 网络命名空间内执行 IPv4 NetworkPolicy。

项目处于实验阶段。**NetworkPolicy 默认开启**；没有被策略选中的 Pod 并不因此被默认拒绝。可以在新安装时显式关闭策略，基础 SNAT 仍需 nftables。

## 核心特性

- 只使用 IPvLAN L3S；Pod 地址由标准 `host-local` 插件从本节点 PodCIDR 分配。
- 监听 Node，从已同步缓存的全量快照规划 Host-GW 路由，周期校准并在失败后重试。
- 支持经父接口出站的 SNAT，以及本地 ClusterIP 后端的回流 SNAT；Service DNAT 仍由 kube-proxy 完成。
- 策略启用时，CNI 等到宿主机和 Pod 两侧的规则安装成功才完成 ADD。
- Agent 监听并过滤、合并 Pod、Namespace 和 NetworkPolicy 事件，按 Informer 本地缓存和 Endpoint 登记全量计算期望策略，仅增量下发变化的 nftables 对象；定期检查并修复规则漂移。
- CNI 支持 ADD 后续失败时回滚、幂等 DEL；Agent 重启后从 API 和本地登记恢复状态。

## 系统架构

```mermaid
flowchart LR
    K8s["Kubernetes API：Node / Pod / Namespace / NetworkPolicy"] --> Agent[xnetd]
    Agent --> Config["/run/xnet/subnet.json"]
    Agent --> Conflist["10-xnet.conflist"]
    Kubelet["kubelet / CRI"] --> Conflist --> CNI["xnet CNI"]
    Config --> CNI
    CNI --> IPvlan["ipvlan"] --> IPAM["host-local"]
    IPvlan --> Pod["Pod netns：IPvLAN L3S"]
    CNI --> Registry["Endpoint 登记与 ready 确认"]
    Registry <--> Agent
    Agent --> Host["节点：IPvLAN / Host-GW / ip xnet_nat"]
    Agent --> NFT["宿主机与 Pod：inet xnet_policy（可选）"]
    Proxy["kube-proxy"] --> Service["节点：ip kube-proxy / Service DNAT"]
```

## 部署前

- 使用专用的 IPv4 Linux kubeadm 测试集群；Node 已分配 `spec.podCIDR`，`kube-system/kubeadm-config` 提供 Pod 和 Service 网段。
- 节点的 IPv4 InternalIP 必须能经其他节点的父接口直接到达，节点 PodCIDR 互不重叠。XNet 不做隧道或路由传播。
- 使用 Linux 5.13+、支持 IPvLAN L3S、conntrack 和原生 nftables 的节点，并预先启用 IPv4 转发（`net.ipv4.ip_forward=1`）。所有部署都需要可用的 `nft`（镜像内置）；启用策略还需 `setns`。Service 使用原生 nftables kube-proxy，由集群管理员配置；XNet 不读取或修改 kube-proxy 配置。
- 容器运行时的 CNI 二进制目录应为 `/opt/cni/bin`，配置目录应为 `/etc/cni/net.d`。镜像内置官方 `ipvlan` 和 `host-local`；Helm 部署时 Agent 自动补装缺失插件，复用已有且支持 CNI 1.0.0 的插件。如果已有插件不兼容，Agent 会报错并停止初始化，不会覆盖它。
- 不能与其他主 CNI 混用。启用策略时，CRI 必须传递 Pod 身份并将 Pod netns 放在 `/run/netns`（或通过 Chart 以相同绝对路径挂载）；所有通过 XNet 接入的容器（包括集群插件）均须满足[安全要求](docs/network-policy.md#权限和安全要求)。

## 快速部署

**Helm Chart 是唯一维护的 Kubernetes 部署配置。** 先准备所有节点都能拉取、架构匹配的镜像；镜像拉取策略为 `IfNotPresent`，不要复用标签。

```bash
make image IMAGE=registry.example.com/xnet:dev
make push IMAGE=registry.example.com/xnet:dev
make deploy IMAGE=registry.example.com/xnet:dev K8S_CONTEXT=xnet-test MASTER_INTERFACE=ens192
```

推送和部署必须显式指定 `IMAGE`；部署和卸载必须显式指定 `K8S_CONTEXT`。新安装只使用基础数据面时，部署可传 `NETWORK_POLICY=false`。部署不会构建或推送镜像，也不允许原地切换现有 Release 的策略模式。

**切换策略模式或卸载前**，先停止调度、回收使用 XNet 的 Pod 并确认 CNI DEL 完成。正常退出会撤下 XNet 的 CNI 二进制、配置、设备和自有 NAT 表，保留共享插件、Host-GW 路由和策略表。`make uninstall` 只完成 Helm 阶段：确认 Agent 都已停止后，按[安全停用步骤](docs/network-policy.md#安全停用步骤)在每个目标节点运行同版本 `xnetd cleanup-routes` 并单独处理策略表；只运行 Helm 会留下路由。

## 开发与测试

`make build` 构建本地二进制。测试入口按职责划分：

| 命令 | 环境 | 验证内容 |
| --- | --- | --- |
| `make test` | Go，无需 root | 配置校验与默认值、地址和路由计算、策略规则及内部状态 |
| `make test-race` | Go、C 编译器 | Go 单元测试及竞态检测 |
| `make check` | 非特权环境 | 静态检查、单元测试和基础构建验证 |
| `make test-integration` | Linux netns、root、标准 CNI 插件 | 内核网络、CNI/IPAM、策略执行及故障恢复 |
| `make test-e2e` | Linux、Docker、kind、kubectl、Helm | 真实 Kubernetes 部署、Pod 网络、Service 和 NetworkPolicy 语义 |

详细依赖、测试套件、配置和故障排查见[开发与测试指南](docs/development.md)。

`xnetd` 只从 Kubernetes 获取 CIDR：集群网段来自 `kubeadm-config`，本节点网段来自 `Node.spec.podCIDR`。本实现面向全新安装，不迁移旧防火墙规则。

## 已知限制

- 仅 IPv4 单栈；不支持在不相邻的 underlay 上做 Host-GW，不提供自研 IPAM 或 kube-proxy 替代方案。
- 策略只覆盖经 XNet 管理的 IPv4 Pod 接口，不覆盖 `hostNetwork` 和额外网卡。本节点流量有 Kubernetes 节点例外，不能用作宿主机防火墙。
- 出口 SNAT 仅覆盖从指定父接口出站的流量；本节点 PodCIDR 变化前应先排空节点。
- 不提供 HostPort 端口映射；Kubernetes Service 仍由 kube-proxy 处理。
- CNI `CHECK` 需要运行时传入成功 ADD 的 `prevResult`，会校验委托插件、Pod IPvLAN/IPv4 地址和直连默认路由；策略开启时只核对该容器的 Endpoint 登记，不检查跨节点连通性或 nftables 规则。CHECK 不实现 CNI 1.1 的 `GC` 和 `STATUS`。
- `DEL` 按 ADD 缓存中的原始委托配置清理，失败时保留缓存并可重试。若缓存损坏，应先检查日志并恢复/排查委托与 IPAM 状态；不要直接删除缓存来代替资源释放。

## 技术文档

- [系统架构与状态管理](docs/architecture.md)
- [IPvLAN L3S 数据面、Service 与排障](docs/datapath.md)
- [NetworkPolicy 语义、权限与安全停用](docs/network-policy.md)
- [开发、测试、构建与部署](docs/development.md)
- [NetworkPolicy 示例](examples/network-policy/)

## License

[Apache License 2.0](LICENSE)。
