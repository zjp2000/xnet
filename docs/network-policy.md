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

控制器使用单个协调循环，每秒轮询本机 Endpoint，发现资源或登记变化、上次失败或审计到期时才重新计算。每轮从 Informer Cache 的 Lister 读取当前资源（不额外访问 API Server），结合已验证的 Endpoint 构建临时 Snapshot，全量计算 Selector 集合、隔离范围和允许规则，再生成宿主机与 Pod netns 的 nftables 期望状态。失败时保留待协调标志，下次轮询读取最新状态重试。

- 对本机，Endpoint 的 IP 必须属于本节点分配池，Pod 的 Namespace、Name、UID、NodeName 与 API 对象对应，netns 的设备号和 inode 必须对应当前打开的句柄。可在 kubelet 尚未更新 `status.podIP` 时完成初始规则。对远端，只使用满足安全条件且有有效 IPv4 的非终止 Pod；冲突地址不参与 selector 放行。
- 每个 Namespace 分别编译各方向的隔离集合与允许规则。`podSelector` 单独出现时使用策略所属 Namespace；与 `namespaceSelector` 同时出现时，两个条件都要满足。多条策略的允许规则做并集，不用后一条覆盖前一条。
- 普通 selector 用地址集合；命名端口按目标 Pod 的端口定义、传输协议和数字端口匹配。`ipBlock` 编译为 IPv4 地址匹配并排除 `except` 前缀；端口范围在规则中表示。Service 路径的宿主机匹配基于转换后的后端，而非 ClusterIP。

## nftables 对象与增量更新

宿主机和 Pod 都使用 `inet xnet_policy`。宿主机 `host_in`、`host_out`、`host_fwd` 把属于本节点分配池的流量送入方向链。宿主机规则使用 Pod IP → verdict map 分派到相应命名空间链，或返回。没有有效登记或未获批准的本机 IP 不会因为缺少一条隔离策略就被放行。以下仅展示分派关系：

```nft
map ingress_by_pod_ip { type ipv4_addr : verdict; }
chain incoming {
    ip daddr vmap @ingress_by_pod_ip
    counter drop
}
```

Pod 的 `pod_in` / `pod_out` 执行同节点检查，阻止接口上的 IPv6，并在 `pod_out` 校验 IPv4 源地址。Pod 表使用本地相关成员；宿主机表维护需要的跨节点成员。

对象键、名称和规则顺序稳定。同一轮编译共享语义相同的 Selector Set。Agent 比较期望状态与上一次成功应用的状态，增量下发变化的 Chain、Set 和 Verdict Map 元素；标签更新通常只修改成员。相同输入不会重复写入，未变化的链不重建。

控制面采用全量计算，成本随 Pod 和 Selector 数量增加；事件过滤、合并及空闲快速返回减少无谓计算，数据面仍进行增量更新。不承诺未经验证的大规模集群性能。多个 Informer Cache 之间不提供事务一致性，依靠后续事件收敛；单个 netns 内一次 nftables 批处理原子提交，不承诺所有节点、netns 同时生效。

Agent 定期审计（约 30 秒），比较无计数器的状态，必要时重建被删除或篡改的自有表。普通策略收敛和 Endpoint 登记轮询不会等到审计周期。避免使用会清空整个 nftables ruleset 的外部防火墙命令。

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

有 NetworkPolicy API 对象不等于两侧规则都已安装。卡在 ADD 时检查目标节点 Agent 日志、配置中 `policyDir` 和登记的 UID / netns。开启策略后，不要为了排障放宽业务容器权限。

### 安全停用步骤

1. 停止向相关节点调度工作负载，停止或迁出使用 XNet 的 Pod（包括节点上依赖 XNet 的系统 Pod）。等待 kubelet 完成 DEL，核对 Endpoint、委托缓存和对应 IPAM 租约已撤下。不要先删除 CNI 文件。
2. 执行 `make uninstall K8S_CONTEXT=xnet-test`（非默认 Release 或 Namespace 时传 `HELM_RELEASE`、`NAMESPACE`），确认 Agent 都已正常退出。核对节点不存在 XNet 的 CNI 配置、接口、路由和 NAT 链；离线或强制终止过的节点必须单独检查。
3. 策略会保留宿主机表。确认本机无业务 Pod、Agent 已停后，在相关节点检查并仅删除 `sudo nft delete table inet xnet_policy` 对应的自有表。登记目录为空时可用 `rmdir` 删除；非空时先查明相应 DEL 状态，不清空全局 ruleset 或 IPAM 目录。
4. 如需更改开关，确认停用完成后以目标配置重新部署，再创建 Pod。不要在既有工作负载运行时切换。
