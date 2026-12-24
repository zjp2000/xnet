# IPvLAN L3S 数据面

[项目首页](../README.md) · [策略挂点](network-policy.md#放在哪里检查) · [排障命令](troubleshooting.md#路由与接口)

追踪请求时先看目的地址。直连 Pod IP、节点地址和 ClusterIP 可能从同一块 Pod 网卡发出，却经过不同的过滤位置。下文用同一组地址对比这些路径，图中只标出影响选路、策略和地址转换的关键步骤。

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

每个 IPvLAN 子接口复用所属父设备 MAC，内核根据目的 IP 交付报文。L3S 允许宿主机 conntrack 同时跟踪出站和回包，是 XNet 使用 nftables NAT 的前提。

## 节点与 Pod 如何接入

`xnetd` 启用 IPv4 转发，在父接口上创建 IPvLAN L3S `xnet`，分配 NodeCIDR 首个可用地址，从而建立本地连通路由。`host-local` 从剩余可用地址分配 Pod IP。`/30` 仅剩一个 Pod 地址，`/31`、`/32` 不满足分配要求。

Pod `eth0` 的地址掩码是 **NodeCIDR** 的掩码。委托创建接口后，XNet 配置 `default dev eth0 scope link`，没有 `via`。IPvLAN 在子接口发送后由内核分发或在宿主机路由表选路，Pod 不需要为虚拟网关维护静态邻居。underlay 仍会正常解析对端节点的 MAC。

每轮从完整 Node 快照构造路由：先规范化本地及已分配的远端 CIDR，校验都在集群 PodCIDR 内且不重叠。按 Node 地址顺序选首个 IPv4 InternalIP，忽略 ExternalIP 和 IPv6。已分配 CIDR 但无 IPv4 InternalIP 的 Node 仍参与网段校验，但不生成路由。合法同步会撤销其旧路由。下一跳必须为集群 PodCIDR 外的 IPv4 单播地址（Go `IsGlobalUnicast`）。每轮按配置的父接口名重新读取 ifindex。

**XNet 必须独占 IPv4 main 表 protocol 200**（不处理默认路由）。这是部署约定，不是内核提供的所有权认证。不会按 PodCIDR 认领其他协议的路由。外部同前缀或位于期望网段内的更具体路由使整轮规划报错、零写入。外部默认路由、更宽覆盖路由和无关路由保留。其他表和 IPv6 不在管理范围。

同步读取内核并只写差异，稳态及接管正确路由时零写入。先按原始条目删除确实过期或需重建的路由，再替换、最后新增。同前缀唯一的普通 metric 0 单路径受管项，仅网关或出口变化时使用 `RouteReplace`。不满足条件且能安全区分的项精确删除后重建，否则报错保留现场。IPv4 FIB dump 不支持内核端按目的前缀过滤，XNet 在替换阶段共用一次新的 main 表快照，按替换前缀核对原条目仍唯一且未变化。复查与写入间仍有竞争窗口，`RouteReplace` 不是按协议号条件替换。**这些前缀不得有并发写入者**。多条写入无全局事务，不回滚已成功项。运行中约 5 秒后从最新状态重试，且每 30 秒检查手动删路由等漂移。

普通退出、初始化失败、策略失败不会主动清空远端路由。重启接管不是无损重启。退役节点按[安全停用步骤](deployment.md#安全停用步骤)运行显式清理。

```text
172.24.0.0/24 dev xnet proto kernel scope link src 172.24.0.1
172.24.1.0/24 via 192.0.2.102 dev lab-parent proto 200
```

## Pod 间通信、宿主机与外网

```mermaid
flowchart TD
    A["A1 · Pod OUTPUT"] --> D{"目的地址"}
    D -->|"同节点 A2"| L["同父接口直投 → A2 INPUT"]
    D -->|"节点 xnet 地址"| X["本地 IPvLAN 端点"]
    D -->|"远端 Pod 或外部地址"| H["节点 A · OUTPUT"]
    H -->|"B1：保留源地址"| G["经 192.0.2.102 到节点 B"]
    G --> I["节点 B · INPUT → B1"]
    H -->|"外部：经父接口"| N["POSTROUTING · SNAT"]
    N --> E["外部服务看到 192.0.2.101"]
```

宿主机主动访问 A1 时，检查 `ip -4 route get 172.24.0.2` 是否选中 `xnet`。反向从 A1 访问宿主机时，使用 `172.24.0.1` 上监听的服务。父接口地址与 `xnet` 地址属于不同端点，不能互相替代。

| 路径（请求方向） | 选路与转换 | 回包 |
| --- | --- | --- |
| A1 `.0.2` → A2 `.0.3` | 同一父接口下按目的地址直投：源 Pod `OUTPUT`、目标 Pod `INPUT`，不经宿主机过滤链。不做 NAT | 直接投递给 A1 |
| A1 `.0.2` → B1 `.1.2` | Pod `OUTPUT` 后交给 A 的 `OUTPUT`。A 的 Host-GW 路由指定 `192.0.2.102`。B 的宿主机 `INPUT` 后交付 B1，没有 SNAT | 对端使用对应 Host-GW 路由，保留原 Pod IP |
| A1 `.0.2` ↔ A 的 `xnet` `.0.1` | `xnet` 是同父接口 IPvLAN 子接口。作为本地三层端点直连，无需借用父接口 IP | 节点的本地 PodCIDR 路由经 `xnet` 返回 |
| A1 `.0.2` → 外部 `192.0.2.1` | A 按实际路由经父接口发出。`POSTROUTING` 匹配后将源改为 `192.0.2.101` | 外部只需知道节点地址。A 的 conntrack 反向转换后交付给 A1 |

可在 [Datapath 集成测试](../test/integration/datapath.sh)中核对：它验证双向跨节点、宿主机 `xnet`、外部收包端观察到的源地址，以及 Node 变化和重启后数据面是否仍正常。

## ClusterIP 与 kube-proxy 的边界

对 `172.23.0.10:8080`（本地）或 `172.23.0.11:8080`（远端）的连接仍从 Pod 无网关默认路由发出。在宿主机 `OUTPUT` 中，原生 nftables kube-proxy 把目的 IP/端口改成 Endpoint 的 `:8081` 后重新选路。XNet 不配置 Service DNAT，策略的宿主机 `OUTPUT` 检查看到的是 **DNAT 后**的后端 IP/端口。

- **本地 A2**：DNAT 后走本机 `xnet`。在 `POSTROUTING` 匹配本地回流 SNAT，把源从 `172.24.0.2` 改成 `172.24.0.1`。否则 A2 会直接向 A1 回包，绕过宿主机反向 NAT。变换后 A2 向 `xnet` 回包，conntrack 恢复 Service 地址和客户端地址。此路径还经过 A2 的 Pod `INPUT`，应用见到 `xnet` 地址。
- **远端 B1**：DNAT 后通过 Host-GW 到 B 的宿主机 `INPUT`，不使用 XNet 的本地回流 SNAT。B 使用 Host-GW 路由把回包送回 A，A 的 conntrack 恢复 Service 源地址。
- **Pod 自访自身的 Service 后端**与上述不同 Pod 回流不同：kube-proxy 可先对自访连接做 SNAT。在固定 kind 镜像的实测中，kube-proxy 的 NAT `output` 优先级为 `-100`，`postrouting` 为 `100`。不同 Pod 的本地 Service 连接使 XNet 回流计数加一。自访连接的 conntrack 显示已转换源，XNet 计数不变。不要只凭 Service 可达性判断哪一方做了 SNAT。

### 同一请求在不同位置的地址

假定 A1 发起 TCP 连接。表中省略客户端临时端口，最后一行表示客户端收到的回复。

| 观察点 | 本地后端 A2 | 远端后端 B1 |
| --- | --- | --- |
| Pod 发出 | `172.24.0.2 → 172.23.0.10:8080` | `172.24.0.2 → 172.23.0.11:8080` |
| 节点 A 完成 DNAT | `172.24.0.2 → 172.24.0.3:8081` | `172.24.0.2 → 172.24.1.2:8081` |
| 后端实际收到 | `172.24.0.1 → 172.24.0.3:8081` | `172.24.0.2 → 172.24.1.2:8081` |
| 反向转换后 | `172.23.0.10:8080 → 172.24.0.2` | `172.23.0.11:8080 → 172.24.0.2` |

这也解释了两个常见现象。策略限制后端端口时要检查 TCP 8081。应用记录客户端 IP 时，本地后端看到的可能是节点 `xnet` 的地址。要判定实际选择的后端，结合 EndpointSlice、conntrack 和后端日志，不能只看 Service 的端口。

## Netfilter 挂点如何验证

[Hooks 集成测试](../test/integration/hooks.sh)在独立 netns 安装测试规则，用新 TCP 连接和 nftables 计数器验证挂点，并在删除规则后确认恢复。该测试验证了：同节点直投不经过宿主机 `INPUT`、`OUTPUT`、`FORWARD`。跨节点发出经过源宿主机 `OUTPUT`，收包经过目标宿主机 `INPUT` 而不经过目标 Pod 的 `INPUT`。跨节点、外部流量、本地回流及模拟 Service DNAT 后的目标端口。这里不把一般的 Linux 路由模型当作 XNet 的实测结论。

## XNet 管理的 NAT 规则

XNet 独占 `ip xnet_nat`。无论策略是否开启，均在宿主机安装一条 `postrouting` NAT 基链（hook `postrouting`，policy `accept`，priority `110`，排在通常为 `100` 的 `srcnat` 后）：

1. **出口 SNAT**：当前源属于本节点 PodCIDR，当前目的不在集群 PodCIDR，经父接口出站，`fib saddr type != local` 排除宿主机本地源，且 conntrack 原始目的不在 ServiceCIDR 时执行 `counter masquerade`。
2. **本地 Service 回流 SNAT**：当前源和目的都在本节点 PodCIDR，经 `xnet` 出站，且 conntrack 原始目的在 ServiceCIDR 时执行 `counter masquerade`。不要求源 Pod 与后端 Pod 相同。

`ct original ip daddr` 检查 DNAT 前的目的地址，`ip daddr` 检查当前后端地址。即使 Service 被 DNAT 到外部地址，出口规则也不会误命中。Agent 在初始化或重启时用一个批次重建 NAT 表（计数归零），不会随 Node 事件重置。正常退出只删除自有 NAT 表。策略模块管理 `inet xnet_policy`，kube-proxy 管理 `ip kube-proxy`，三张表各自独立。

接口、路由和规则检查见[故障排查](troubleshooting.md#路由与接口)。
