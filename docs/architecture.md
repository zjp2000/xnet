# XNet 系统架构

## 设计目标与组件

XNet 用 IPvLAN L3S 和节点三层路由连接 IPv4 Pod：无需封装，但依赖节点间的直连 underlay。节点上的长驻 Agent 负责需要跨 Pod 协调的状态；CNI 是运行时按调用启动的短进程，不为每次 ADD/DEL 建立 Kubernetes Watch。Chart 发布的 `10-xnet.conflist` 只包含 `xnet`；`xnet` 委托标准 `ipvlan` 创建或删除链路，后者调用 `host-local` 分配或释放 IP。

```mermaid
flowchart LR
    API[Kubernetes API] --> N[Node Informer]
    API --> P[Pod / Namespace / NetworkPolicy Informer]
    N --> A[NodeController]
    A --> DP["xnet 接口、Host-GW、iptables"]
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

`xnetd` 在调用 Kubernetes 或接触主机前先校验三个 CIDR 输入：全部未给定走 Kubernetes，`pod-cidr`、`service-cidr`、`node-cidr` 三项齐全走 Standalone，提供一项或两项直接报错。Standalone 关闭策略；显式请求策略会被拒绝。未指定父接口时从 IPv4 默认路由查找。

```mermaid
flowchart TD
    Start["parseOptions → agent.Run → ValidateAndDefault"] --> Mode{CIDR 输入模式}
    Mode -->|全空| Kube["Kubernetes Client → kubeadm-config → Node Informer"]
    Mode -->|三项齐全| Standalone["准备插件 → 本机网络初始化 → 空 Peer 路由协调"]
    Mode -->|不完整| Error["启动失败，不调用 Kubernetes、不改主机"]
    Kube --> Prepare["撤下旧 subnet（策略或安装开启）→ 准备插件"]
    Prepare --> Cache["等待 Node handler 缓存同步（最多 2 分钟）"]
    Cache --> CIDR["等待本机 PodCIDR（无两分钟超时）"]
    CIDR --> Routes["初始化设备 / NAT → 全量路由协调"]
    Routes --> Policy{策略开启?}
    Policy -->|是| PolicyRun["受管理的 policy.Run；Node 协调同时运行"]
    PolicyRun --> Ready["首次策略应用成功后关闭 ready"]
    Ready --> Recheck["读取最新 Node 快照并复核路由"]
    Policy -->|否| RecheckLocal["复核上下文和本地 Node"]
    Recheck --> Publish["写 subnet；按安装开关原子发布 conflist"]
    RecheckLocal --> Publish
    Standalone --> Publish
    Publish --> Stable["Node 事件 + 30 秒校准；失败约 5 秒重试"]
    Stable --> Cleanup["取消并等待后台任务 → 按归属清理资源"]
```

Node Informer handler 只过滤和发送容量为 1 的唤醒通知。首次缓存同步后和每次协调时均从 Lister 读取最新快照；远端缺 PodCIDR 或 IPv4 InternalIP 暂不生成路由，非法 CIDR、重叠网段及外部主表路由冲突会使整轮规划零写入。路由按 main 表 protocol 200 管理，差异协调只增删变化项，不先清空再重建。每 30 秒校准内核状态；失败保留进程与已发布配置，约 5 秒后重读内核重算。持续远端冲突会阻止整批本轮更新，解除后再全量收敛。初始化/首轮失败不发布；本地 PodCIDR 初始化后消失或变化则退出，不热切换。

规划需对本地和远端 CIDR 做范围检查，对 10、100、1000 个远端节点的纯内存工作按全量快照执行；这是预期的规模成本，基准不包含 Netlink。Agent 的单一事件循环独占设备、路由和文件写入；策略协程只持有配置副本。策略的 Informer 预热现在从本机网络初始化和首次路由成功后开始，因此网络就绪更早，但策略缓存预热不再与网络初始化并行。

Agent 仅在启动时校验依赖：对宿主机已有的普通可执行插件文件发送 CNI `VERSION`，要求支持 1.0.0。缺失时从镜像的 `/opt/xnet/cni` 复制并校验，再原子发布且不覆盖已有文件。不兼容、无法执行或超时均停止初始化。两个依赖就绪后才原子替换 XNet 二进制。

路由就绪后以原子替换发布 `subnet.json`；启用策略时还须等到策略初次同步且宿主机规则下发成功。最后原子发布 conflist，避免运行时先看到新配置、而插件或节点状态还未就绪。

收到退出信号或首个致命错误后，Agent 取消共享上下文，等待 Node Informer 与 Policy 协程完全退出，再按资源归属撤下本实例已发布的 conflist 和 subnet，清理设备、iptables 与已接管的 Host-GW 路由，最后删除本实例安装的 XNet 二进制。逐项清理即使有失败仍继续并汇总错误。共享插件与 nftables 策略表保留。进程被强制杀死时不会执行上述清理，重新启动时按当前 API 和本地状态重建。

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
        C-->>Runtime: 返回错误；清理失败保留缓存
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

DEL 不读当前 `subnet.json`，因此 Agent 不在线或配置已撤下时，仍能按 ADD 时的网段和委托参数清理。**先撤下 Endpoint，再归还 IP**；若记录名缺失、非法或文件删除失败，不猜测、不释放 IP，保留缓存供重试。有效记录已经不存在时，可重复清理。Pod netns 已消失时同样需要 DEL 释放 IPAM。

## 状态的位置与所有权

| 状态 | 位置 | 用途 |
| --- | --- | --- |
| 节点子网 | `/run/xnet/subnet.json` | PodCIDR、ServiceCIDR、NodeCIDR、父接口及可选 `policyDir` |
| Delegate Cache | 默认 `/var/lib/cni/xnet/<ContainerID>` | 保存 ADD 委托参数及实际记录名；不是 API 缓存 |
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

每轮只编译选中本机有效 Endpoint 的策略；远端 Pod 仍提供活跃 Peer 的成员。Host Renderer 将 PodBinding 转成按 IP 和方向分发的 verdict map，Pod Renderer 直接展开该绑定的两个方向并使用本地 Set 成员。缺失绑定不会视为不隔离。纯成员变化不重写链，目标变化可更新组合与 verdict。

API 暂时不可用时，现有规则不会因 Watch 断线被撤掉；新事件在 API 恢复后同步。读取登记或写入规则失败会重试，不能在失败时假定新规则已经生效。各 netns 分别单批提交，先 Pod 后 Host，成功后才确认本轮票据。增量更新、规则漂移及 IPv4 策略边界见 [NetworkPolicy 实现](network-policy.md)；具体通信路径见 [IPvLAN L3S 数据面](datapath.md)。
