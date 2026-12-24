# XNet 系统架构

[项目首页](../README.md) · [数据路径](datapath.md) · [策略实现](network-policy.md)

从一个 Pod 的创建过程读起，可以把系统分成两个生命周期。节点启动时，Agent 准备可供多个 Pod 共用的网络。每次创建 sandbox 时，CNI 只为这次调用分配和记录资源。两者通过节点文件交换状态，策略开启时还要完成一次带票据的确认。

## 源码导航

| 关注点 | 入口 | 阅读时关注的问题 |
| --- | --- | --- |
| 节点初始化 | [agent.go](../internal/agent/agent.go)、[network.go](../internal/agent/network.go) | 何时允许 CNI 读取配置？ |
| 插件安装 | [cni_install.go](../internal/agent/cni_install.go) | 哪些文件归 Agent，哪些插件要保留？ |
| 路由协调 | [node_controller.go](../internal/agent/node_controller.go)、[route_plan.go](../internal/datapath/route_plan.go)、[route.go](../internal/datapath/route.go) | 快照校验、差异规划、内核写入如何分开？ |
| 接口与 NAT | [device.go](../internal/datapath/device.go)、[nat.go](../internal/datapath/nat.go) | 本地地址和出站转换在哪里建立？ |
| CNI 调用 | [cni.go](../cmd/xnet/cni.go)、[delegate.go](../cmd/xnet/delegate.go)、[state.go](../cmd/xnet/state.go) | 为什么先写缓存再委托？ |
| 网络校验 | [check.go](../cmd/xnet/check.go) | CHECK 能证明哪些局部状态？ |
| 策略协调 | [controller.go](../internal/policy/controller.go)、[compiler.go](../internal/policy/compiler.go)、[apply.go](../internal/policy/apply.go) | 哪些规则写成功后才确认 Endpoint？ |

## 设计目标与组件

XNet 用 IPvLAN L3S 和节点三层路由连接 IPv4 Pod：无需封装，但依赖节点间的直连 underlay。节点上的长驻 Agent 负责需要跨 Pod 协调的状态。CNI 是运行时按调用启动的短进程，不为每次 ADD/DEL 建立 Kubernetes Watch。Chart 发布的 `10-xnet.conflist` 只包含 `xnet`。`xnet` 委托标准 `ipvlan` 创建或删除链路，后者调用 `host-local` 分配或释放 IP。

```mermaid
flowchart LR
    API[Kubernetes API] --> N[Node Informer]
    API --> Cluster[kubeadm-config]
    Cluster --> A
    API --> P[Pod / Namespace / NetworkPolicy Informer]
    N --> A[NodeController]
    A --> DP["xnet 接口、Host-GW、ip xnet_nat"]
    A --> S[subnet.json]
    A --> F[10-xnet.conflist]
    CRI["容器运行时"] --> F --> C["xnet: cmdAdd / cmdDel"]
    S --> C
    C --> D[ipvlan] --> IPAM[host-local]
    C --> E[Endpoint Registry]
    C --> B[Delegate Cache]
    P --> R["controller.reconcile"]
    E <--> R
    R --> NFT[节点和 Pod nftables]
```

## Agent 生命周期

`xnetd` 的 Agent 模式依赖 Kubernetes。独立的 `cleanup-routes` 命令不访问 API。从 `kube-system/kubeadm-config` 读取 PodCIDR、ServiceCIDR，并按 `NODE_NAME`（未设置则用当前主机名）查找 Node，读取 `spec.podCIDR`。未指定父接口时从 IPv4 默认路由查找。

```mermaid
flowchart TD
    Start["解析参数、确定父接口"] --> Kube["Kubernetes Client → kubeadm-config → 确定节点名"]
    Kube --> Prepare["撤下旧 subnet（策略或安装开启）→ 准备插件"]
    Prepare --> Cache["等待 Node handler 缓存同步（最多 2 分钟）"]
    Cache --> CIDR["等待本机 PodCIDR（无两分钟超时）"]
    CIDR --> Routes["校验 CIDR → 配置设备和地址 → 原子提交 NAT → 首次路由协调"]
    Routes --> Policy{策略开启?}
    Policy -->|是| PolicyRun["受管理的 policy.Run。Node 协调同时运行"]
    PolicyRun --> Ready["首次策略应用成功后关闭 ready"]
    Ready --> Recheck["读取最新 Node 快照并复核路由"]
    Policy -->|否| RecheckLocal["复核上下文和本地 Node"]
    Recheck --> Publish["写 subnet。按安装开关原子发布 conflist"]
    RecheckLocal --> Publish
    Publish --> Stable["Node 事件 + 30 秒校准。失败约 5 秒重试"]
    Stable --> Cleanup["取消并等待后台任务 → 按归属清理资源"]
```

Node Informer handler 只过滤和发送容量为 1 的唤醒通知。每轮从 Lister 读取完整快照，将其交给数据面一次性解析、排序和校验。同一份快照也核对本地 Node 与已配置的 PodCIDR。空 CIDR 的远端跳过，有 CIDR 但未选到 IPv4 InternalIP 的远端仍参与网段校验，其旧受管路由在合法同步中撤销。非法 CIDR、重叠、非法下一跳或外部冲突会使规划零写入。首轮成功才进入后续发布流程。首轮失败按原路径退出，已做的写入不回滚。运行时远端错误约 5 秒后重读内核重算。没有 Node 事件时也每 30 秒校准。本地 Node 或 PodCIDR 丢失、CIDR 变化则退出，不热切换。

Agent 的单一事件循环负责路由写入，不保存路由缓存或失败计划。策略协程只持有配置副本。策略 Informer 从本机网络初始化和首次路由成功后才开始预热。内核归属、替换条件和排障见[数据面](datapath.md)，内存基准见[开发指南](development.md#host-gw-基准)。

Agent 仅在启动时校验依赖：对宿主机已有的普通可执行插件文件发送 CNI `VERSION`，要求支持 1.0.0。缺失时从镜像的 `/opt/xnet/cni` 复制并校验，再原子发布且不覆盖已有文件。不兼容、无法执行或超时均停止初始化。两个依赖就绪后才原子替换 XNet 二进制。

设备、地址、NAT 和首次路由都就绪后，以原子替换发布 `subnet.json`。启用策略时还须等到策略初次同步且宿主机规则下发成功。最后按安装开关原子发布 conflist，避免运行时先看到新配置、而插件或节点状态还未就绪。NAT 批次失败时不发布配置，撤销本次创建的设备，但不删除事务前已有的 NAT 表。

收到退出信号或首个致命错误后，Agent 取消上下文，等 Node Informer 与 Policy 协程退出，再按归属撤下本实例发布的 conflist 和 subnet，清理设备与 `ip xnet_nat`，最后删除本实例安装的 XNet 二进制。清理错误仍会汇总。共享插件、nftables 策略表及 Host-GW 路由不清空，XNet 不操作 `ip kube-proxy`。SIGKILL 会跳过上述清理。新 Agent 首轮接管正确路由、修复漂移并撤销已确认过期的路由。设备重建、NAT 清理、父接口变化仍可能中断通信。长期离线的 Agent 留下的路由可能过时。Helm 卸载后须[逐节点显式清理](deployment.md#安全停用步骤)。

## CNI ADD 与回滚

```mermaid
sequenceDiagram
    participant Runtime as kubelet / CRI
    participant C as xnet cmdAdd
    participant Sub as subnet.json / Delegate Cache
    participant IP as ipvlan / host-local
    participant E as Endpoint Registry
    participant A as xnetd
    Runtime->>C: ADD（stdin 配置、netns、容器与 Pod 身份）
    C->>Sub: ReadConf，生成并先写入委托缓存
    C->>IP: DelegateAdd 得到 Pod IPv4 和接口
    C->>C: configurePodDefaultRoute
    opt 策略开启
        C->>E: Register（复用缓存中的 basename）
        A->>E: 读取登记并核对 Pod UID / netns
        A->>A: 安装 Pod 规则及主机规则
        A-->>E: 写入与登记票据对应的 ready
        E-->>C: ready
    end
    alt 成功
        C-->>Runtime: 输出 CNI Result
    else 委托成功后配置或策略失败
        C->>E: Forget（若策略开启）
        C->>IP: DelegateDel（注销成功后）
        C-->>Runtime: 返回错误。清理失败保留缓存
    end
```

委托的地址掩码保留 NodeCIDR，XNet 把结果及 Pod 内默认路由设为直接从接口发送，不使用 `host-local` 返回的网关。身份非法或子网配置无效时会在建立附件前报错。策略登记、等待及回滚细节见[首包隔离](network-policy.md#首包隔离)。

## CNI DEL 与幂等清理

```mermaid
sequenceDiagram
    participant R as Runtime
    participant C as xnet cmdDel
    participant Cache as Delegate Cache
    participant E as Endpoint Registry
    participant IP as ipvlan / host-local
    R->>C: DEL
    C->>Cache: 按容器 ID 读取 ADD 时的配置
    alt 无缓存
        C-->>R: 幂等成功
    else 有缓存
        opt 缓存开启了策略
            C->>E: Forget（只使用缓存的记录名）
        end
        C->>IP: DelegateDel：回收链接与 IPAM
        C->>Cache: 仅清理成功时删除缓存
        C-->>R: 返回结果
    end
```

DEL 不读当前 `subnet.json`，因此 Agent 不在线或配置已撤下时，仍能按 ADD 时的网段和委托参数清理。**先撤下 Endpoint，再归还 IP**。若记录名缺失、非法或文件删除失败，不猜测、不释放 IP，保留缓存供重试。有效记录已经不存在时，可重复清理。Pod netns 已消失时同样需要 DEL 释放 IPAM。

## CNI CHECK 的边界

CHECK 需要运行时提供成功 ADD 的 `prevResult`，并读取 ADD 缓存。它不读当前 subnet 文件、不改缓存、不修复网络，也不清理资源。XNet 把本次 `prevResult` 注入缓存委托配置并调用 `ipvlan CHECK`（由 ipvlan 检查 host-local 租约），然后检查目标 netns 中的 IPvLAN L3S、接口状态、预期 IPv4/掩码及主路由表直连默认路由。策略启用时只读取对应容器的 Endpoint 登记并核对地址、接口、netns inode 与可用的 Pod 身份，不以 `.ready` 证明当前 nftables 规则正确。规则漂移仍由 Agent 校准。

CHECK 若提示缺少 `prevResult`，应检查运行时是否保留并传入 ADD Result。缓存读取或解析失败时先排查缓存与资源状态。不能直接删缓存代替正常 DEL。正常 DEL 的委托清理或缓存删除失败会明确报错并保留可重试状态。CNI 仍不实现 `GC` / `STATUS`，也不负责验证跨节点连通性。

## 状态的位置与所有权

| 状态 | 位置 | 用途 |
| --- | --- | --- |
| 节点子网 | `/run/xnet/subnet.json` | PodCIDR、ServiceCIDR、NodeCIDR、父接口及可选 `policyDir` |
| Delegate Cache | 默认 `/var/lib/cni/xnet/<ContainerID>` | 保存 ADD 委托参数及实际记录名。不是 API 缓存 |
| host-local IPAM | `/var/lib/cni/networks/<CNI 网络名>/` | 每节点地址分配与租约 |
| Endpoint Registry | `<subnet-file>.policy` | 当前 Pod 身份、IP、netns 身份、票据和 ready 确认 |

## 策略协调与故障恢复

```mermaid
flowchart TD
    API[Pod、Namespace、NetworkPolicy Informer] --> Wake[有效事件过滤与合并]
    Wake --> Sync[controller.reconcile]
    CNI[CNI Register / Forget] --> Records[Endpoint 登记变化]
    Records --> Sync
    Audit[失败重试与定期审计] --> Sync
    Sync --> Snapshot[校验 Endpoint 并读取 Lister 构建 Snapshot]
    Snapshot --> Compile[筛选活跃策略，编译片段并合并为共享策略组]
    Compile --> Binding[PodBinding 与共享 Set 成员]
    Binding --> NFT[渲染 Host verdict map 和各 Pod 的 NFT State]
    NFT --> Diff[计算 NFT Diff]
    Diff --> Apply[先下发全部 Pod 表，再下发 Host 表]
    Apply --> Ready[校验票据并写入 Endpoint ACK]
```

每轮只编译选中本机有效 Endpoint 的策略。远端 Pod 仍提供活跃 Peer 的成员。Host Renderer 将 PodBinding 转成按 IP 和方向分发的 verdict map，Pod Renderer 直接展开该绑定的两个方向并使用本地 Set 成员。缺失绑定不会视为不隔离。纯成员变化不重写链，目标变化可更新组合与 verdict。

API 暂时不可用时，现有规则不会因 Watch 断线被撤掉。新事件在 API 恢复后同步。读取登记或写入规则失败会重试，不能在失败时假定新规则已经生效。各 netns 分别单批提交，先 Pod 后 Host，成功后才确认本轮票据。增量更新、规则漂移及 IPv4 策略边界见 [NetworkPolicy 实现](network-policy.md)。具体通信路径见 [IPvLAN L3S 数据面](datapath.md)。


## 故障与恢复边界

| 现场 | 自动处理 | 仍需确认 |
| --- | --- | --- |
| API Watch 短暂断开 | 保留已应用规则，恢复后继续同步 | 断连期间的新增策略可能还未生效 |
| Agent 重启 | 重读 API 和本地登记，重新协调路由与策略 | 设备和 NAT 重建可能中断连接 |
| 委托成功后 ADD 失败 | 走清理路径，合并返回清理错误 | 若回滚失败，检查缓存和 IPAM 租约 |
| DEL 委托失败 | 保留可重试状态 | 先修复插件或 netns 问题，再让运行时重试 |
| 受管路由丢失 | Node 事件或周期同步触发修复 | 外部冲突需要先核实归属 |
| nftables 规则漂移 | 周期审计并重新应用 | 逐个 netns 核对，单次 ACK 只能说明当时的结果 |
| 本机 PodCIDR 变化 | 本地状态错误使 Agent 退出 | 排空节点，核对地址规划后重新初始化 |

出现故障时，先确定失败发生在发布节点配置、创建 sandbox，还是已接入后的转发阶段。具体检查见[故障排查](troubleshooting.md)。
