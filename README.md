# XNet

XNet 是面向 IPv4 Kubernetes 集群的实验性 CNI 插件。Pod 通过 **IPvLAN L3S** 接入节点网络，跨节点流量按 **Host-GW** 路由直接转发。节点 Agent 用原生 **nftables** 实现出口 SNAT、Service 本地回流 SNAT 和 NetworkPolicy。

适合在节点之间能直接到达对方下一跳的 Linux 测试集群里观察三件事：Pod 如何获得网络、跨节点报文如何选路，以及一条 Kubernetes 策略如何变成内核规则。

[快速体验](#快速体验) · [部署指南](docs/deployment.md) · [策略实验](examples/network-policy/README.md) · [故障排查](docs/troubleshooting.md)

## 工作原理

```mermaid
flowchart TD
    API["Kubernetes API"] --> A["xnetd · 每节点一个 Agent"]
    CRI["容器运行时"] --> C["xnet · CNI 调用"]
    A --> S["节点子网配置"]
    S --> C
    C --> D["ipvlan 与 host-local"]
    D --> P["Pod eth0"]
    C <-->|"Endpoint 登记与确认"| A
    A --> H["节点接口、路由与 NAT"]
    A --> N["宿主机与 Pod 策略表"]
```

- **创建 Pod** 时，CNI 读取节点配置，先保存委托参数，再调用 `ipvlan` 和 `host-local`。开启策略时，必须等 Agent 成功安装两侧规则并确认本次登记，ADD 才会成功。
- **节点变化** 时，Agent 从 Informer 缓存读取完整 Node 快照，校验前缀和下一跳，只修改有差异的路由。周期校准可以修复丢失的受管路由。
- **策略变化** 时，Agent 重新计算本机 Endpoint 的期望规则，复用共享集合与策略链，按差异提交。没有策略选中某个方向时，该方向默认不隔离。

## 快速体验

在仓库根目录执行。需要 Linux 5.13+、IPvLAN L3S、conntrack、nftables，以及 Docker、kind、kubectl、Helm 3、GNU Make、jq 和 Python 3。首次运行需要构建镜像并下载依赖，详见 [kind 环境与资源清理](docs/development.md#kind-e2e)。

```bash
make test-e2e SUITE=connectivity
```

脚本创建一主两从的独立 kind 集群，通过 Helm 安装 XNet，检查 Pod 地址、连通性、宿主机访问和出口 SNAT。外部回显服务运行在 Docker 网络中，无需访问公网来验证 SNAT。看到 `PASS: connectivity` 后仍需等待脚本以 0 退出，确认清理也成功。

**想继续动手实验时**，首次运行就选下面的命令。两个命令任选一个，每次都会重新建集群。

```bash
make test-e2e SUITE=connectivity KEEP_CLUSTER=1
```

按终端提示导出本次专用的 `KUBECONFIG`，核对 `kubectl config current-context` 和 `kubectl get nodes -o wide`，再做[三 Pod 隔离实验](examples/network-policy/README.md)。保留终端打印的清理命令。完整套件最后会执行卸载，保留环境做实验时请指定 `connectivity`。

## 技术选择与限制

| 选择 | 收益 | 需要满足的条件 |
| --- | --- | --- |
| IPvLAN L3S | 子接口共享父接口 MAC，可结合连接跟踪做 NAT | 同节点直投和跨节点路径的过滤位置不同 |
| Host-GW | 无需隧道封装，能直接从节点路由表追踪下一跳 | 父接口能直达其他节点的 IPv4 InternalIP，独占 main 表 protocol 200 |
| host-local | 每个节点独立分配地址 | Node 必须有互不重叠的 PodCIDR，变更前先排空 |
| 双侧 nftables | 同时覆盖同节点直投和 Service 转换后的访问 | Agent 需要进入 Pod netns，工作负载须满足[安全要求](docs/network-policy.md#权限和安全要求) |

## 数据面性能

在本次同一台 PVE 主机上的三 VM Kubernetes 实验集群中（Kubernetes v1.35.10、Debian 12、Linux 6.1、每台 VM 4 vCPU / 8 GiB、MTU 1500），按 Pod IPv4 直连、无被选中策略测得：

| CNI | 同节点 1 流 (Gbit/s) | 跨节点 1 流 (Gbit/s) | 同节点 8 流 (Gbit/s) | 跨节点 8 流 (Gbit/s) | 同节点 RTT (ms) | 跨节点 RTT (ms) |
|---|---:|---:|---:|---:|---:|---:|
| XNet | 23.098 | 20.147 | 61.289 | 17.514 | 0.028 | 0.229 |
| Flannel host-gw | 23.489 | 19.375 | 61.197 | 17.000 | 0.027 | 0.248 |
| Calico | 16.768 | 16.770 | 52.424 | 16.598 | 0.047 | 0.247 |
| Cilium | 20.343 | 16.616 | 65.093 | 16.788 | 0.036 | 0.246 |

TCP 和空闲 ICMP RTT 均报告五轮中位数；跨节点是同一物理主机上的跨 VM，不代表跨物理机结果。五轮范围重叠处不据此做确定性排名。见[完整测试配置、每轮数据和复现步骤](docs/benchmark.md)。

## 功能范围

| 能力 | 当前支持 |
| --- | --- |
| Pod 网络 | IPv4 单栈、IPvLAN L3S、同节点与跨节点、经 `xnet` 接口访问宿主机 |
| CNI | ADD、失败回滚、幂等 DEL、带 `prevResult` 的 CHECK。未实现 GC 和 STATUS |
| Service | 原生 nftables kube-proxy 负责 DNAT，XNet 处理本地回流。NodePort 未验收，不提供 HostPort |
| NetworkPolicy | 实验性，默认开启。覆盖 XNet 管理的 IPv4 Pod 接口，支持 Ingress 和 Egress |
| 范围之外 | IPv6、双栈、隧道、额外网卡和 hostNetwork 的策略隔离 |

## 部署到测试集群

使用专用的 IPv4 kubeadm 集群，确保没有其他主 CNI。先按[部署指南](docs/deployment.md)核对网段、权限、插件及路由归属，再构建镜像并用 Helm 安装。关闭策略仍需要 nftables。

**卸载前先回收 Pod，等待 CNI DEL 完成。** Helm 卸载后仍有路由和策略表需要逐节点核对，详见[安全停用步骤](docs/deployment.md#安全停用步骤)。

## 阅读与开发

| 想解决的问题 | 从这里开始 |
| --- | --- |
| Agent 何时发布配置，ADD 失败后谁负责清理？ | [系统架构与状态管理](docs/architecture.md) |
| 为什么本地 Service 后端看到的客户端地址会变化？ | [数据路径与 NAT](docs/datapath.md) |
| 一条允许规则如何映射到 nftables？ | [NetworkPolicy 实现](docs/network-policy.md) |
| Pod 卡在创建阶段或只有跨节点不通怎么办？ | [故障排查](docs/troubleshooting.md) |
| 修改代码后运行哪些检查？ | [开发与测试](docs/development.md) |

本地构建用 `make build`，单元测试用 `make test`，非特权综合检查用 `make check`。运行 `make help` 查看全部入口。

## License

[Apache License 2.0](LICENSE)
