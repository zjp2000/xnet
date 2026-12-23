# Kubernetes NetworkPolicy 实现

## 功能与边界

XNet 的 IPv4 nftables NetworkPolicy 仍是实验功能，在 Kubernetes 和 Helm 中默认开启。可以在全新部署时显式关闭；Standalone 不支持策略。没有策略选中的 Pod 在相应方向不隔离。被隔离的方向匹配任一允许规则即可；一条连接若同时涉及隔离的源和目标，必须分别通过 Egress 与 Ingress。

支持 IPv4 `ipBlock` / `except`、Pod 与 Namespace selector（含联合匹配）、TCP/UDP/SCTP、数字和命名端口、`endPort`。已建立/关联连接的回复通过相应策略检查。Pod 的自身节点流量有节点例外；不要把它当作宿主机防火墙。`hostNetwork`、额外挂载接口、IPv6 不在策略范围内。NodePort、非 Pod Service 后端和大规模性能未验收；XNet 不提供 HostPort。

## 放在哪里检查

| 数据路径 | Egress | Ingress |
| --- | --- | --- |
| 同节点 Pod 直投 | 源 Pod `OUTPUT` | 目标 Pod `INPUT` |
| 跨节点 | 源宿主机 `OUTPUT` | 目标宿主机 `INPUT`（宿主机规则还覆盖 `FORWARD` 的本地池入站） |
| 外部访问 | 源宿主机 `OUTPUT`，在出口 SNAT 之前 | 到 Pod 的外部流量在其宿主机检查 |
| ClusterIP | 源宿主机 `OUTPUT`，按 DNAT 后的 Endpoint IP / 端口 | 本地回流由源宿主机 `OUTPUT` 在回流 SNAT 前检查；远端由目标节点入站检查 |

只在宿主机布置规则会遗漏同节点直投；只在 Pod 放规则又不能覆盖跨节点入站，也不能按 DNAT 后的目的地址评价 ClusterIP。挂点基于 [Hooks 验证](../test/integration/hooks.sh)，详细报文路径见[数据面](datapath.md#netfilter-挂点如何验证)。

## 监听、身份与编译

`policy.Run` 使用 client-go Informer 监听全集群的 Pod、Namespace 和 NetworkPolicy，过滤无关更新，通过容量为 1 的 channel 合并事件。先等待三个事件处理器同步及本机数据面初始化，再执行首次协调；规则应用成功后才通知 Agent Ready。

控制器使用单个协调循环，每秒轮询本机 Endpoint，发现资源或登记变化、上次失败或审计到期时才重新计算。每轮从 Informer Cache 的 Lister 读取当前资源（不额外访问 API Server），结合已验证的 Endpoint 构建临时 Snapshot，先绑定本机策略目标，再编译被引用的规则片段和成员集合，最后生成宿主机与 Pod netns 的 nftables 期望状态。失败时保留待协调标志，下次轮询读取最新状态重试。

- 对本机，Endpoint 的 IP 必须属于本节点分配池，Pod 的 Namespace、Name、UID、NodeName 与 API 对象对应，netns 的设备号和 inode 必须对应当前打开的句柄。可在 kubelet 尚未更新 `status.podIP` 时完成初始规则。对远端，只使用满足安全条件且有有效 IPv4 的非终止 Pod；冲突地址不参与 selector 放行。
- 仅在存在有效本机 Endpoint 的 Namespace 解析策略的顶层 selector。一条策略只有选中本机 Endpoint 才编译该方向的允许片段；远端 Pod 仍参与活跃片段的 Peer 成员计算。顶层 selector 非法时，该 Namespace 的有效本机 Endpoint 双向隔离，不保留其他策略的 Allow。
- 每个本机 IP 分别绑定 Ingress 和 Egress 的有序策略组合。未选中该方向的策略时显式返回；选中但无允许规则时默认拒绝（保留回复例外）。多条策略的 Allow 取并集，单条规则内的 Peer 并集与 Port 并集取交集；不同规则之间不交叉组合。
- `podSelector` 单独出现时使用策略所属 Namespace；与 `namespaceSelector` 同时出现时，两个条件都要满足。普通 Peer selector 使用共享地址集合，没有普通 target 或隔离范围集合。命名端口用目的 IP、传输协议和实际数字端口组成的元组匹配，Ingress 仍使用被选中目标的命名端口。`ipBlock` 编译为 IPv4 地址匹配并排除 `except` 前缀；端口范围在规则中表示。Service 路径的宿主机匹配基于转换后的后端，而非 ClusterIP。

## nftables 对象与增量更新

宿主机和 Pod 都使用 `inet xnet_policy`。宿主机 `host_in`、`host_out`、`host_fwd` 把属于本节点分配池的流量 `jump` 到方向链。Pod IP → verdict map 中每个已验证 IP 有明确的 `return`（未隔离）或 `goto ig_<hash>` / `goto eg_<hash>`（隔离组合）。同方向、同一组完整策略身份共享一个执行链；组合名不依赖 IP、UID、成员或规则内容。无有效登记或未获批准的本机 IP 不存在于分发表中，未命中即拒绝。以下为简化示例：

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

组合内展开各策略片段并去重，允许时直接 `return` 而非 `accept`。`jump` 入口、`goto` 组合与 `return` 的配合，确保本地 Service 在 Egress 放行之后仍检查 Ingress；不能用一个命中和未命中都返回的独立子链表达允许结果。只有隔离链中的已建立/关联回复方向享有回复例外，原请求方向继续受当前规则约束。

Pod 的 `pod_in` / `pod_out` 执行同节点检查，阻止接口上的 IPv6，并在 `pod_out` 校验 IPv4 源地址。Pod 仅将自己的两方向组合直接展开到固定 `incoming` / `outgoing`，不复制宿主机 map 或其他组合；未批准 Endpoint 保留双向隔离路径。每个被引用的唯一 Set 只计算一次成员，宿主机使用全体有效 Peer，Pod 使用本机成员视图。

对象键、名称和规则顺序稳定。Agent 比较期望状态与上一次成功应用的状态：纯 Peer 标签或 IP 变化只更新相关 Set 元素；远端成员不会改变 Pod 的本地 Set。目标变化可以替换一个方向的 verdict；新建组合先创建链，替换同 IP 的 verdict 先删旧元素再加新值，删除链或 Set 前先解除引用。端口修改不改变组合身份，只更新受影响的链和 Pod；最后一个引用消失后回收不再使用的链和 Set。相同输入在非审计轮不写入 nftables。

控制面仍采用每轮临时全量计算，不维护长期依赖索引。无本地目标的策略没有专属内核对象，也不计算其 Peer 成员；普通 Peer Set 跨策略及方向共享。同一策略片段只编译一次，但可能展开于多个不同组合（并非每条策略在内核中永远只有一份）：高度重叠时，宿主机规则数随实际组合数和各组不同 Allow 数量之和增长，理论组合数可呈指数增长，实际组数不超过本地 Endpoint 数（每方向）。见[实测规模对照](#规模对照)。

多个 Informer Cache 之间不提供事务一致性，依靠后续事件收敛；单个 netns 内由 `nft -f -` 一次批处理原子提交。Pod 表先应用，再应用宿主机表；两层都成功才写本轮 Endpoint 确认。成功的 Pod 状态在后续表失败时保留，失败或提交后读回失败的表状态失效并重试。不承诺所有节点、netns 同时生效。

Agent 定期审计（约 30 秒），比较无计数器的状态，必要时重建被删除或篡改的自有表。普通策略收敛和 Endpoint 登记轮询不会等到审计周期。避免使用会清空整个 nftables ruleset 的外部防火墙命令。

### 规模对照

`TestScalePolicyCounts` 和 `BenchmarkScalePolicy` 使用同一批合成数据：100 个本机 Pod、100 个远端 Pod，单 Namespace；`shared` 有 1 个活跃策略和 100 个仅选中远端 Pod 的策略，`ten` 为 10 个互斥组合，`overlap` 为基础策略加 7 个重叠 selector（产生 100 个实际组合）。修改前在 `3d8bb2e` 上加入同一测试数据及 benchmark 计数，未在生产代码保留旧编译器。

以下是实际生成的期望 nftables 对象数量，Ch = 链（含固定入口及 Hook），R = 规则，S = Set（不含 Map）。各场景宿主机都有 2 个 Map、各 100 个元素；代表性 Pod 表均无 Map。

| 分布 | 宿主机 Ch / R / S（旧 → 新） | Pod Ch / R / S（旧 → 新） | 新宿主机隔离组合 |
| --- | --- | --- | ---: |
| shared | 6 / 112 / 203 → 6 / 11 / 1 | 4 / 110 / 203 → 4 / 9 / 1 | 1 |
| ten | 6 / 21 / 21 → 15 / 38 / 10 | 4 / 19 / 21 → 4 / 9 / 1 | 10 |
| overlap | 6 / 19 / 17 → 105 / 624 / 8 | 4 / 17 / 17 → 4 / 15 / 7 | 100 |

三个场景中，新增一个匹配活跃 Peer 的远端 Pod，宿主机均只写一条 `add element`（一个元素、一个 Set），Pod 无写入；相同输入的差分为空。`shared` 中 100 条未命中本机目标的策略不生成对象。`overlap` 的不同组合会重复展开相同片段，624 条宿主机规则中包含组合链入口的回复例外和末尾 drop；没有重复计算每个组合的 Peer 成员，也没有为每个 Pod 复制全部 Set。

同一 Linux amd64 环境，Go 1.27.4，Intel Xeon E5-2673 v3（12 logical CPUs），`-benchmem -count=3`，以下为三次中位数（旧 → 新）。render 计时只生成宿主机和一个代表性 Pod 的期望状态，script 只计算两个已渲染的等价状态之间的差分，均不包含实际 nft 命令或 API 处理。

| 分布 / 阶段 | ns/op | B/op | allocs/op |
| --- | ---: | ---: | ---: |
| shared / compile | 3,252,040 → 660,151 | 420,787 → 119,373 | 8,000 → 2,511 |
| shared / render | 102,853 → 8,576 | 73,259 → 3,765 | 103 → 76 |
| shared / script | 286,026 → 23,756 | 38,592 → 1,536 | 76 → 48 |
| ten / compile | 505,117 → 465,097 | 109,492 → 104,867 | 1,684 → 2,050 |
| ten / render | 20,480 → 19,704 | 11,641 → 8,379 | 93 → 138 |
| ten / script | 83,316 → 33,249 | 5,312 → 2,816 | 64 → 54 |
| overlap / compile | 559,036 → 657,184 | 175,572 → 185,634 | 2,206 → 3,127 |
| overlap / render | 19,609 → 150,206 | 11,403 → 50,811 | 93 → 682 |
| overlap / script | 128,454 → 88,191 | 5,312 → 11,200 | 64 → 66 |

重叠场景的 Host 渲染明显变慢，主要成本是为每个实际组合生成各自的执行链和展开规则；Set 成员仍共享不可变视图，Pod 渲染仍只涉及自己的方向。以上为合成编译和对象度量，不是内核吞吐量或生产负载性能承诺。

## Endpoint 生命周期

默认目录 `/run/xnet/subnet.json.policy` 必须仅允许 Root 访问（`0700`）。文件是 `<namespace>_<pod-name>_<container-id-hash>.json` 与对应 `.ready`。标识取 ContainerID 的 SHA-256 前 32 个十六进制字符，Pod 名必要时截断，使文件名不超过 255 字节。非法名称直接报错；DEL 只按 ADD 时写入委托缓存的记录名处理。

登记包含 Pod UID、IPv4、netns 路径、设备号与 inode、接口名和本次登记票据。CNI 原子发布登记，Agent 校验当前登记后用同一票据返回 `ok` 或拒绝原因，并在写入后再次确认登记未被并发 DEL 撤下。相同 Pod 名的新 sandbox 具有独立记录；先注销本次 Endpoint 并删除确认文件，再委托回收 IP。netns 消失或被替换时，不再把它作为有效登记下发规则。

## 首包隔离

1. Agent 先同步策略缓存并安装宿主机基础规则，再发布带 `policyDir` 的子网配置。
2. ADD 建立 IPv4 接口、关闭该接口 IPv6、登记 Endpoint。**不立即返回成功**。
3. Agent 校验 Pod 身份与安全配置，安装 Pod 侧和主机侧规则，再确认本次票据。CNI 只有匹配到确认才返回成功。
4. 未确认、被拒绝、或等待超时（15 秒）会使 ADD 失败，并按[回滚顺序](architecture.md#cni-add-与回滚)清理。不就绪不会静默切为无策略。

Integration 检查新 Pod 首次流量和命中的拒绝计数器；Kubernetes E2E 只能从容器入口起持续探测，不能观察 CNI ADD 内的全部窗口。API 短暂断连时沿用最后成功应用的规则；Agent 正常停止或崩溃也不主动清空规则。已有 Pod 可能因路由或 NAT 退出清理而中断，不能把保留策略理解为保证网络不中断。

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

- Agent 基础权限包括节点网络管理和 Node `list/watch`、`kubeadm-config` `get`。策略开启才额外授予 `SYS_ADMIN`、Pod/Namespace/NetworkPolicy `list/watch`，并只读挂载 `/run/netns`、启用 `HostToContainer` 挂载传播。Chart 使用 `RuntimeDefault`；目标运行时和 LSM 必须允许 `setns`，启动会实际探测，而不是降级到非隔离模式。
- 普通、Init、临时容器都必须显式 `capabilities.drop: [ALL]`、不得为特权容器；只允许额外添加 `NET_BIND_SERVICE`。建议使用 `allowPrivilegeEscalation: false`、`RuntimeDefault`、非 Root 用户。在业务 Namespace 启用 Pod Security Admission `restricted` 或等效准入，阻止使用宿主机命名空间、`hostPath` 以及事后加入不安全的临时容器。
- CRI 必须传递 Pod Namespace、Name、UID。netns 如果不在 `/run/netns`，需在 Chart 中以其宿主机绝对路径同样挂载；不要用有特权的业务容器替代正确挂载或准入。

## 排障与安全停用

在相关节点检查宿主机 map、规则和计数，必要时用对应 Endpoint 的 `NetNS` 进入同节点 Pod：

```bash
sudo nft -a list table inet xnet_policy
sudo nft list map inet xnet_policy egress_by_pod_ip
sudo nft list map inet xnet_policy ingress_by_pod_ip
sudo nsenter --net="$NETNS" -- nft -a list table inet xnet_policy
```

先用 Pod IP 查询两个方向 Map：`return` 表示该方向不隔离，`goto` 指向当前组合，IP 缺失表示未批准。查看对应 `ig_*` / `eg_*` 链的规则和引用的 Peer/NamedPort Set（Pod netns 则查看固定 `incoming` / `outgoing`）。同节点直投与本地 Service 回流应分别检查 Pod 和宿主机路径；不要假定同 Namespace 的 Pod 共享相同组合。

有 NetworkPolicy API 对象不等于两侧规则都已安装。卡在 ADD 时检查目标节点 Agent 日志、配置中 `policyDir` 和登记的 UID / netns。开启策略后，不要为了排障放宽业务容器权限。

### 安全停用步骤

1. 停止向相关节点调度工作负载，停止或迁出使用 XNet 的 Pod（包括节点上依赖 XNet 的系统 Pod）。等待 kubelet 完成 DEL，核对 Endpoint、委托缓存和对应 IPAM 租约已撤下。不要先删除 CNI 文件。
2. 执行 `make uninstall K8S_CONTEXT=xnet-test`（非默认 Release 或 Namespace 时传 `HELM_RELEASE`、`NAMESPACE`），确认 Agent 都已正常退出。核对节点不存在 XNet 的 CNI 配置、接口、路由和 NAT 链；离线或强制终止过的节点必须单独检查。
3. 策略会保留宿主机表。确认本机无业务 Pod、Agent 已停后，在相关节点检查并仅删除 `sudo nft delete table inet xnet_policy` 对应的自有表。登记目录为空时可用 `rmdir` 删除；非空时先查明相应 DEL 状态，不清空全局 ruleset 或 IPAM 目录。
4. 如需更改开关，确认停用完成后以目标配置重新部署，再创建 Pod。不要在既有工作负载运行时切换。
