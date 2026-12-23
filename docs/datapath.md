# IPvLAN L3S 数据面

## 拓扑与地址规划

下面使用集成测试的地址：PodCIDR `172.24.0.0/21`、ServiceCIDR `172.23.0.0/24`，两个节点共用 `192.0.2.0/24` underlay。

| 项目 | 节点 A | 节点 B |
| --- | --- | --- |
| 父接口（`lab-parent`） | `192.0.2.101/24` | `192.0.2.102/24` |
| NodeCIDR | `172.24.0.0/24` | `172.24.1.0/24` |
| 宿主机 IPvLAN `xnet` | `172.24.0.1/24` | `172.24.1.1/24` |
| Pod `eth0` | A1 `.0.2`、A2 `.0.3` | B1 `.1.2` |

```mermaid
flowchart LR
    A1["Pod A1: 172.24.0.2"] --- PA["Node A: lab-parent"]
    A2["Pod A2: 172.24.0.3"] --- PA
    XA["xnet: 172.24.0.1"] --- PA
    PA <-->|"Host-GW，无封装"| U["192.0.2.0/24 underlay"]
    U <--> PB["Node B: lab-parent"]
    PB --- XB["xnet: 172.24.1.1"]
    PB --- B1["Pod B1: 172.24.1.2"]
    U --- E["外部服务: 192.0.2.1"]
```

每个 IPvLAN 子接口复用所属父设备 MAC，内核根据目的 IP 交付报文。L3S 允许宿主机 conntrack 同时跟踪出站和回包，是 XNet 使用 iptables NAT 的前提。

## 节点与 Pod 如何接入

`xnetd` 启用 IPv4 转发，在父接口上创建 IPvLAN L3S `xnet`，分配 NodeCIDR 首个可用地址，从而建立本地连通路由。`host-local` 从剩余可用地址分配 Pod IP。`/30` 仅剩一个 Pod 地址，`/31`、`/32` 不满足分配要求。

Pod `eth0` 的地址掩码是 **NodeCIDR** 的掩码。委托创建接口后，XNet 配置 `default dev eth0 scope link`，没有 `via`。IPvLAN 在子接口发送后由内核分发或在宿主机路由表选路，Pod 不需要为虚拟网关维护静态邻居；underlay 仍会正常解析对端节点的 MAC。

节点启动时从一次 Node Lister 快照完整构造期望路由；远端增删、CIDR 或所选 IPv4 InternalIP 变化只触发新快照，不保存逐事件的旧/新 Peer。main 表 protocol 200 的 XNet 路由按差异更新，相同项不写入，丢失或漂移项在 30 秒校准或失败后约 5 秒重试时修复。无变化轮次只读取和规划，不写路由。运行期远端非法网段或外部冲突会暂时阻止整批更新，保留规划成功前的现有状态并在重试时重新读取内核；部分 Netlink 写入失败则不保证完整保留旧集合，下轮根据实际内核状态重新收敛。

```text
172.24.0.0/24 dev xnet proto kernel scope link src 172.24.0.1
172.24.1.0/24 via 192.0.2.102 dev lab-parent proto 200
```

## Pod 间通信、宿主机与外网

| 路径（请求方向） | 选路与转换 | 回包 |
| --- | --- | --- |
| A1 `.0.2` → A2 `.0.3` | 同一父接口下按目的地址直投：源 Pod `OUTPUT`、目标 Pod `INPUT`，不经宿主机过滤链；不做 NAT | 直接投递给 A1 |
| A1 `.0.2` → B1 `.1.2` | Pod `OUTPUT` 后交给 A 的 `OUTPUT`；A 的 Host-GW 路由指定 `192.0.2.102`；B 的宿主机 `INPUT` 后交付 B1，没有 SNAT | 对端使用对应 Host-GW 路由，保留原 Pod IP |
| A1 `.0.2` ↔ A 的 `xnet` `.0.1` | `xnet` 是同父接口 IPvLAN 子接口；作为本地三层端点直连，无需借用父接口 IP | 节点的本地 PodCIDR 路由经 `xnet` 返回 |
| A1 `.0.2` → 外部 `192.0.2.1` | A 按实际路由经父接口发出；`POSTROUTING` 匹配后将源改为 `192.0.2.101` | 外部只需知道节点地址；A 的 conntrack 反向转换后交付给 A1 |

可在 [Datapath 集成测试](../test/integration/datapath.sh)中核对：它验证双向跨节点、宿主机 `xnet`、外部收包端观察到的源地址，以及 Node 变化和重启后数据面是否仍正常。

## ClusterIP 与 kube-proxy 的边界

对 `172.23.0.10:8080`（本地）或 `172.23.0.11:8080`（远端）的连接仍从 Pod 无网关默认路由发出。在宿主机 `OUTPUT` 中，iptables 模式的 kube-proxy 将目的 IP/端口改成 Endpoint 的 `:8081` 后重新选路。XNet 不配置 Service DNAT，策略的宿主机 `OUTPUT` 检查看到的是 **DNAT 后**的后端 IP/端口。

- **本地 A2**：DNAT 后走本机 `xnet`。在 `POSTROUTING` 匹配本地回流 SNAT，把源从 `172.24.0.2` 改成 `172.24.0.1`。否则 A2 会直接向 A1 回包，绕过宿主机反向 NAT。变换后 A2 向 `xnet` 回包，conntrack 恢复 Service 地址和客户端地址。此路径还经过 A2 的 Pod `INPUT`，应用见到 `xnet` 地址。
- **远端 B1**：DNAT 后通过 Host-GW 到 B 的宿主机 `INPUT`，不使用 XNet 的本地回流 SNAT。响应回到 A 时，由 A 的 conntrack 恢复 Service 源地址。

## Netfilter 挂点如何验证

[Hooks 集成测试](../test/integration/hooks.sh)在独立 netns 安装测试规则，用新 TCP 连接和 nftables 计数器验证挂点，并在删除规则后确认恢复。该测试验证了：同节点直投不经过宿主机 `INPUT`、`OUTPUT`、`FORWARD`；跨节点发出经过源宿主机 `OUTPUT`，收包经过目标宿主机 `INPUT` 而不经过目标 Pod 的 `INPUT`；跨节点、外部流量、本地回流及模拟 Service DNAT 后的目标端口。这里不把一般的 Linux 路由模型当作 XNet 的实测结论。

## XNet 管理的 NAT 规则

XNet 只在 `nat/POSTROUTING` 定位并维护一个跳转及其链 `XNET-POSTROUTING`：

1. **出口 SNAT**：源属于本节点 PodCIDR、目的不在集群 PodCIDR、源不是宿主机本地地址、出口是父接口、连接原始目标不在 ServiceCIDR 时执行 `MASQUERADE`。
2. **本地 Service 回流 SNAT**：连接原始目标在 ServiceCIDR，DNAT 后源和目的都在本节点 PodCIDR，且出接口为 `xnet` 时执行 `MASQUERADE`。

匹配的是 conntrack 的**原始** Service 目的地址，而不是已经改写的报文目的。重复启动不追加同样的 NAT 规则，正常退出不改动其他组件的链。

## 排障命令与限制

在对应节点和 Pod netns 中分别查看状态（使用一条新连接验证路径，避免复用 conntrack 上的观测）：

```bash
sudo ip -d addr show dev xnet
sudo ip -4 route show proto 200
sudo ip -4 route get 172.24.1.2
sudo iptables -t nat -nvL XNET-POSTROUTING
sudo nsenter --net="$NETNS" -- ip -d addr show dev eth0
sudo nsenter --net="$NETNS" -- ip route show
sudo nsenter --net="$NETNS" -- ip neigh show
```

- 同节点不通先查 L3S、地址和 Pod 侧策略；跨节点再查双向 Host-GW 路由和宿主机策略。Service 单独不通时，核对 kube-proxy 的 DNAT 与 EndpointSlice，再查回流 SNAT 计数。
- 父接口与真正外部出口不同，不会命中 XNet 的出口规则；需要环境本身提供 SNAT 或上游回程路由。
- 集成测试模拟 iptables Service DNAT，不等价于真实 kube-proxy 的 Endpoint 调度。真实集群需用 [E2E](development.md#kubernetes-e2e) 验证。
