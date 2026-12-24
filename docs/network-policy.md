# Kubernetes NetworkPolicy 实现

[项目首页](../README.md) · [运行示例](../examples/network-policy/README.md) · [排查策略](troubleshooting.md#策略与登记)

同节点 Pod 可能直接互通，跨节点请求经过宿主机，Service 请求还会改变目的地址。XNet 根据这些差异选择过滤位置，再把同一套策略分别编译到宿主机和 Pod。

## 功能与边界

XNet 的 IPv4 nftables NetworkPolicy 仍是实验功能，默认开启。可以在全新部署时显式关闭。关闭后 `ip xnet_nat` 仍由 Agent 配置。没有策略选中的 Pod 在相应方向不隔离。被隔离的方向匹配任一允许规则即可。一条连接若同时涉及隔离的源和目标，必须分别通过 Egress 与 Ingress。

支持 IPv4 `ipBlock` / `except`、Pod 与 Namespace selector（含联合匹配）、TCP/UDP/SCTP、数字和命名端口、`endPort`。已建立/关联连接的回复通过相应策略检查。Pod 的自身节点流量有节点例外。不要把它当作宿主机防火墙。`hostNetwork`、额外挂载接口、IPv6 不在策略范围内。NodePort、非 Pod Service 后端和大规模性能未验收。XNet 不提供 HostPort。

## 放在哪里检查

| 数据路径 | Egress | Ingress |
| --- | --- | --- |
| 同节点 Pod 直投 | 源 Pod `OUTPUT` | 目标 Pod `INPUT` |
| 跨节点 | 源宿主机 `OUTPUT` | 目标宿主机 `INPUT`（宿主机规则还覆盖 `FORWARD` 的本地池入站） |
| 外部访问 | 源宿主机 `OUTPUT`，在出口 SNAT 之前 | 到 Pod 的外部流量在其宿主机检查 |
| ClusterIP | 源宿主机 `OUTPUT`，按 DNAT 后的 Endpoint IP / 端口 | 本地回流由源宿主机 `OUTPUT` 在回流 SNAT 前检查。远端由目标节点入站检查 |

只在宿主机布置规则会遗漏同节点直投。只在 Pod 放规则又不能覆盖跨节点入站，也不能按 DNAT 后的目的地址评价 ClusterIP。挂点基于 [Hooks 验证](../test/integration/hooks.sh)，详细报文路径见[数据面](datapath.md#netfilter-挂点如何验证)。

## 监听、身份与编译

策略启用时，Node 网络初始化和首次路由协调成功后启动 `policy.Run`。Node 协调器不等策略缓存，可以继续校验本地状态并协调远端路由。Agent 只有在三个策略 Informer 同步、首次规则应用全部成功且收到一次性 ready 后，才再读最新 Node 快照、复核路由并发布 subnet 与 conflist。关闭策略时不启动策略协程，首轮路由和本地状态复核通过后即可发布。

控制器使用单个协调循环，每秒轮询本机 Endpoint，发现资源或登记变化、上次失败或审计到期时才重新计算。每轮打开并校验 Endpoint netns，然后从 Informer Cache 的 Lister 读取当前资源（不额外访问 API Server），构建只读 Snapshot。Compiler 只编译生效的策略片段、复用策略组并建立本地 PodBinding。Selector 解析不依赖 nftables 地址方向，Membership 注册共享 Set 并分别计算宿主机与本机成员。最后由 Renderer 生成宿主机与 Pod netns 的 nftables 期望状态。失败时保留待协调标志，下次轮询读取最新状态重试。

- 对本机，Endpoint 的 IP 必须属于本节点分配池，Pod 的 Namespace、Name、UID、NodeName 与 API 对象对应，netns 的设备号和 inode 必须对应当前打开的句柄。可在 kubelet 尚未更新 `status.podIP` 时完成初始规则。对远端，只使用满足安全条件且有有效 IPv4 的非终止 Pod。冲突地址不参与 selector 放行。
- 仅在存在有效本机 Endpoint 的 Namespace 解析策略的顶层 selector。一条策略只有选中本机 Endpoint 才编译该方向的允许片段。远端 Pod 仍参与活跃片段的 Peer 成员计算。顶层 selector 非法时，该 Namespace 的有效本机 Endpoint 双向隔离，不保留其他策略的 Allow。
- 每个身份已确认的本机 IP 都有一个 PodBinding，分别引用 Ingress 和 Egress 的有序策略组合。无绑定表示隔离。有绑定但某方向无策略组表示该方向不隔离。有组但无允许规则表示默认拒绝（保留回复例外）。多条策略的 Allow 取并集，单条规则内的 Peer 并集与 Port 并集取交集。不同规则之间不交叉组合。
- `podSelector` 单独出现时使用策略所属 Namespace。与 `namespaceSelector` 同时出现时，两个条件都要满足。普通 Peer selector 使用共享地址集合，没有普通 target 或隔离范围集合。命名端口用目的 IP、传输协议和实际数字端口组成的元组匹配，Ingress 仍使用被选中目标的命名端口。`ipBlock` 编译为 IPv4 地址匹配并排除 `except` 前缀。端口范围在规则中表示。Service 路径的宿主机匹配基于转换后的后端，而非 ClusterIP。

## 从一条策略追踪到内核

以 [allow-ingress.yaml](../examples/network-policy/allow-ingress.yaml) 为例。假设同一个 Namespace 中，节点 A 上有 `web`（172.24.0.3）和 `client`（172.24.0.2），节点 B 上有 `other`（172.24.1.2），各自的 `role` 标签与名字一致。此处只应用这一条策略，先排除源端 Egress 的影响。

```mermaid
flowchart TD
    E["API 事件与本机 Endpoint"] --> S["Snapshot · 身份与地址"]
    S --> C["Compiler · 方向、目标与允许条件"]
    C --> B["PodBinding · web 的 Ingress 组合"]
    C --> M["Membership · client 地址集合"]
    B --> R["Renderer · 生成两侧期望状态"]
    M --> R
    R --> D["比较上次成功状态"]
    D --> P["写入 Pod 表"]
    P --> H["写入宿主机表"]
    H --> A["确认仍匹配的登记票据"]
```

1. [快照](../internal/policy/snapshot.go)核实本机登记，关联 API 中的身份、标签与地址。[编译器](../internal/policy/compiler.go)选中 `role=web`，将它的 Ingress 设为隔离，允许同 Namespace 的 `role=client` 访问 TCP 8080。
2. [集合计算](../internal/policy/membership.go)得到客户端地址 `172.24.0.2`。节点 A 的宿主机视图和 web 的本地视图都包含这个地址。
3. [渲染器](../internal/policy/render.go)让宿主机 `ingress_by_pod_ip` 中的 `172.24.0.3` 指向隔离组合链。在 web netns 内，相同允许条件展开到 `incoming`。本机 client 访问 8080 命中允许规则，远端 other 在节点 A 的入站检查中被拒绝。
4. 若将远端 other 的标签改成 `role=client`，且其身份与地址有效，节点 A 的宿主机 Peer 集合增加 `172.24.1.2`。web 的本机 Peer 集合保持原样。仅成员变化时，策略组合无需重建。
5. 删除唯一选中 web 入站方向的策略后，已批准的 web 恢复入站不隔离，宿主机分发表对应值改为 `return`。若仍有 default-deny，入站继续隔离。仅清理不再被引用的对象。

可用[配套实验](../examples/network-policy/README.md)再加入源端隔离，观察同一请求何时需要两侧同时放行。

## nftables 对象与增量更新

宿主机和 Pod 都使用 `inet xnet_policy`。宿主机 `host_in`、`host_out`、`host_fwd` 把属于本节点分配池的流量 `jump` 到方向链。Host Renderer 将绑定转换成 Pod IP → verdict map，每个已验证 IP 有明确的 `return`（未隔离）或 `goto ig_<hash>` / `goto eg_<hash>`（隔离组合）。同方向、同一组完整策略身份共享一个执行链。组合名不依赖 IP、UID、成员或规则内容。无有效登记或未获批准的本机 IP 不存在于分发表中，未命中即拒绝。以下为简化示例：

```nft
map ingress_by_pod_ip {
    type ipv4_addr : verdict;
    elements = { 172.24.1.2 : goto ig_example, 172.24.1.3 : return }
}
chain incoming {
    ip daddr vmap @ingress_by_pod_ip
    counter drop
}
chain ig_example {
    ct direction reply ct state { established, related } return
    ip saddr @peer_frontend tcp dport 8080 return
    counter drop
}
```

组合内展开各策略片段并去重，允许时直接 `return` 而非 `accept`。`jump` 入口、`goto` 组合与 `return` 的配合，确保本地 Service 在 Egress 放行之后仍检查 Ingress。不能用一个命中和未命中都返回的独立子链表达允许结果。只有隔离链中的已建立/关联回复方向享有回复例外，原请求方向继续受当前规则约束。

Pod 的 `pod_in` / `pod_out` 执行同节点检查，阻止接口上的 IPv6，并在 `pod_out` 校验 IPv4 源地址。Pod Renderer 直接读取绑定，将自己的两方向组合展开到固定 `incoming` / `outgoing`，不复制宿主机 map 或其他组合。未批准 Endpoint 保留双向隔离路径。每个被引用的唯一 Set 只计算一次成员，宿主机使用全体有效 Peer，Pod 使用本机成员视图。

对象键、名称和规则顺序稳定。Agent 比较期望状态与上一次成功应用的状态：纯 Peer 标签或 IP 变化只更新相关 Set 元素。远端成员不会改变 Pod 的本地 Set。目标变化可以替换一个方向的 verdict。新建组合先创建链，替换同 IP 的 verdict 先删旧元素再加新值，删除链或 Set 前先解除引用。端口修改不改变组合身份，只更新受影响的链和 Pod。最后一个引用消失后回收不再使用的链和 Set。相同输入在非审计轮不写入 nftables。

控制面仍采用每轮临时全量计算，不维护长期依赖索引。无本地目标的策略没有专属内核对象，也不计算其 Peer 成员。普通 Peer Set 跨策略及方向共享。同一策略片段只编译一次，但可能展开于多个不同组合（并非每条策略在内核中永远只有一份）：高度重叠时，宿主机规则数随实际组合数和各组不同 Allow 数量之和增长，理论组合数可呈指数增长，实际组数不超过本地 Endpoint 数（每方向）。见[实测规模对照](#规模对照)。

多个 Informer Cache 之间不提供事务一致性，依靠后续事件收敛。单个 netns 内由 `nft -f -` 一次批处理原子提交。Pod 表先应用，再应用宿主机表。两层都成功才写本轮 Endpoint 确认。成功的 Pod 状态在后续表失败时保留，失败或提交后读回失败的表状态失效并重试。不承诺所有节点、netns 同时生效。

Agent 定期审计（约 30 秒），比较无计数器的状态，必要时重建被删除或篡改的自有表。普通策略收敛和 Endpoint 登记轮询不会等到审计周期。避免使用会清空整个 nftables ruleset 的外部防火墙命令。

### 规模对照

`TestScalePolicyCounts` 验证 100 个本机 Pod、100 个远端 Pod 的三种策略分布：`shared` 为 1 个共享组合（另有 100 条策略只匹配远端目标），`ten` 为 10 个互斥组合，`overlap` 为 100 个实际重叠组合。三个场景中，新增匹配活跃 Peer 的远端 Pod 都只产生一条宿主机 `add element`，不修改 Pod 表。高度重叠仍会增加需要展开的宿主机规则数。

`BenchmarkFullNodePolicy` 测量从编译到宿主机及全部本机 Pod 渲染、差分的用时和分配，覆盖 10/100、100/1000、100/5000 个本机/集群 Pod。`BenchmarkPolicyChanges` 还报告 Host 和 Pod 差量脚本的字节数及发生变更的 Pod 数。已删除的 Endpoint 无需再写 Pod 表。这些是控制面合成基准，不包含内核下发、API、NetNS 或磁盘 I/O，也不代表生产吞吐量。

## Endpoint 生命周期

默认目录 `/run/xnet/subnet.json.policy` 必须仅允许 Root 访问（`0700`）。文件是 `<namespace>_<pod-name>_<container-id-hash>.json` 与对应 `.ready`。标识取 ContainerID 的 SHA-256 前 32 个十六进制字符，Pod 名必要时截断，使文件名不超过 255 字节。非法名称直接报错。DEL 只按 ADD 时写入委托缓存的记录名处理。

登记包含 Pod UID、IPv4、netns 路径、设备号与 inode、接口名和本次登记票据。CNI 原子发布登记。登记、注销与 ACK 写入互斥。Agent 写前后都核对登记，使用同一票据返回 `ok` 或拒绝原因，且不清理属于新票据的确认。相同 Pod 名的新 sandbox 具有独立记录。先注销本次 Endpoint 并删除确认文件，再委托回收 IP。netns 消失或被替换时，不再把它作为有效登记下发规则。

CNI CHECK 只读取对应 ContainerID 的单条登记，核对记录归属、登记 IP、接口、netns device/inode，以及运行时提供时的 Pod namespace/name/UID。它不要求 `.ready` 存在，也不把 `.ready` 当作当前 nftables 规则正确的证明。规则漂移仍由 Agent 审计修复。CHECK 不遍历全目录，也不触碰 nftables。

## 首包隔离

1. Agent 先同步策略缓存并安装宿主机基础规则，再发布带 `policyDir` 的子网配置。
2. ADD 建立 IPv4 接口、关闭该接口 IPv6、登记 Endpoint。**不立即返回成功**。
3. Agent 校验 Pod 身份与安全配置，安装 Pod 侧和主机侧规则，再确认本次票据。CNI 只有匹配到确认才返回成功。
4. 未确认、被拒绝、或等待超时（15 秒）会使 ADD 失败，并按[回滚顺序](architecture.md#cni-add-与回滚)清理。不就绪不会静默切为无策略。

Integration 检查新 Pod 首次流量和命中的拒绝计数器。Kubernetes E2E 只能从容器入口起持续探测，不能观察 CNI ADD 内的全部窗口。API 短暂断连时沿用最后成功应用的规则。Agent 正常停止或崩溃也不主动清空规则。Agent 不会因退出主动清空 Host-GW 路由，但设备、NAT 清理或父接口变化仍可能中断已有 Pod 的通信。

## 策略示例

[示例目录](../examples/network-policy/)内的标准 NetworkPolicy 可应用于专用测试 Namespace（使用 `kubectl --context=xnet-test -n <测试命名空间> apply -f <文件>`）：

| 示例 | 用途 |
| --- | --- |
| [default-deny.yaml](../examples/network-policy/default-deny.yaml) | 隔离 `role=client` 和 `role=web` 的双向流量 |
| [allow-ingress.yaml](../examples/network-policy/allow-ingress.yaml) | 允许客户端访问 Web 的 TCP 8080 |
| [allow-egress.yaml](../examples/network-policy/allow-egress.yaml) | 放行同 Namespace Web 及示例 CoreDNS（按实际标签调整） |
| [namespace-selector.yaml](../examples/network-policy/namespace-selector.yaml) | 允许受信 Namespace 中匹配标签的客户端 |
| [named-port.yaml](../examples/network-policy/named-port.yaml) | 目标 Web Pod 必须声明名为 `http` 的端口 |
| [ip-block.yaml](../examples/network-policy/ip-block.yaml) | 允许指定 IPv4 前缀的 HTTPS，并排除子前缀 |

## 权限和安全要求

- Agent 基础权限包括节点网络管理和 Node `list/watch`、`kubeadm-config` `get`。策略开启才额外授予 `SYS_ADMIN`、Pod/Namespace/NetworkPolicy `list/watch`，并只读挂载 `/run/netns`、启用 `HostToContainer` 挂载传播。Chart 使用 `RuntimeDefault`。目标运行时和 LSM 必须允许 `setns`，启动会实际探测，而不是降级到非隔离模式。
- 普通、Init、临时容器都必须显式 `capabilities.drop: [ALL]`、不得为特权容器。只允许额外添加 `NET_BIND_SERVICE`。建议使用 `allowPrivilegeEscalation: false`、`RuntimeDefault`、非 Root 用户。在业务 Namespace 启用 Pod Security Admission `restricted` 或等效准入，阻止使用宿主机命名空间、`hostPath` 以及事后加入不安全的临时容器。
- CRI 必须传递 Pod Namespace、Name、UID。netns 如果不在 `/run/netns`，需在 Chart 中以其宿主机绝对路径同样挂载。不要用有特权的业务容器替代正确挂载或准入。

[核对 map 与 Endpoint](troubleshooting.md#策略与登记) · [安全停用步骤](deployment.md#安全停用步骤)
