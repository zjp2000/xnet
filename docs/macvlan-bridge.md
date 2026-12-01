# 数据面详解：macvlan bridge

> **一句话定位**：每个 Pod 拥有独立 MAC 地址，宿主机上的 `xnet` 子接口直接充当 Pod 的**真实默认网关**；无需静态邻居、TC 重定向或跨节点路由，结构最直观。

| 配置项 | 值 |
| --- | --- |
| **部署清单** | [`script/kube-deploy/xnet-macvlan.yaml`](../script/kube-deploy/xnet-macvlan.yaml) |
| **关键启动参数** | `-stick-cni-type=macvlan -stick-cni-mode=bridge` |
| **跨节点要求** | 节点父接口处于**同一二层网络**，且底层网络允许单个网口出现多个源 MAC |
| **与其他模式对比** | [IPvLAN L2](ipvlan-l2.md)（共享 MAC + 虚拟网关 + TC） · [IPvLAN L3S](ipvlan-l3s.md)（三层 host-gw 路由） |

> [!NOTE]
> 这里的 **`bridge` 是 macvlan 子接口的工作模式**，并不会在宿主机上新建一个 Linux Bridge（网桥）设备。

---

## 1. 网络拓扑与地址规划

宿主机的 `xnet` 与各个 Pod 的 `eth0` 都是挂载在父接口（下文记为 `$PARENT`）下的 macvlan 子接口，彼此拥有独立的 MAC 地址：

```text
                ┌─────────────── 宿主机 (Node) ───────────────┐
                │                                             │
                │   ┌───────────┐          ┌───────────┐      │
                │   │  Pod A    │          │  Pod B    │      │
                │   │ eth0      │          │ eth0      │      │
                │   │172.24.0.2 │          │172.24.0.3 │      │
                │   │(独立 MAC)  │          │(独立 MAC)  │      │
                │   └─────┬─────┘          └─────┬─────┘      │
                │         │                      │            │
                │   ┌─────┴──────────────────────┴─────┐      │
                │   │    macvlan bridge (内核二层交换)   │◄───┐ │
                │   └─────────────────┬────────────────┘    │ │
                │                     │                 ┌───┴─┴─────────┐
                │               ┌─────┴─────┐           │ 宿主机 xnet    │
                │               │  $PARENT  │           │ 172.24.0.1/21 │
                │               │ (物理网卡) │           │ (真实默认网关) │
                │               └─────┬─────┘           └───────────────┘
                └─────────────────────┼───────────────────────┘
                                      │
                               ═══════╧═══════ 底层二层交换网络
```

### 地址分配示例

假设集群配置为：集群 PodCIDR `172.24.0.0/21`、本节点 PodCIDR `172.24.0.0/24`、ServiceCIDR `172.23.0.0/24`：

| 用途 | 示例地址 | 说明 |
| --- | --- | --- |
| **宿主机 `xnet`** | `172.24.0.1/21` | 宿主机侧真实接口，同时作为本节点 Pod 的默认网关 |
| **Pod 分配范围** | `172.24.0.2 – 172.24.0.255` | 两端均含；掩码使用**集群掩码 `/21`**，因此 `.255` 不是广播地址（集群广播地址为 `172.24.7.255`） |

> [!TIP]
> [`NetworkInfo`](../internal/subnet/address.go) 使用**集群掩码**决定合法主机地址，用**节点 PodCIDR** 切分分配区间。
> 如果节点拿到的是中间网段（例如 `172.24.1.0/24`），`.0` 在 `/21` 下是可用地址，因此 `xnet` 取 `172.24.1.0/21`，Pod 从 `172.24.1.1` 开始分配。

---

## 2. 流量路径详解

由于 Pod 网卡配置的是集群级 `/21` 掩码，所有集群 Pod 都被视为同一链路上直连；只有发往 Service 或集群外部的流量才经过默认网关 `xnet`：

| 流量目的地 | 实际转发路径 | 关键前提 / 注意事项 |
| --- | --- | --- |
| **同节点 Pod** | Pod 直接 ARP 目标 Pod，通过同一 `$PARENT` 下的 macvlan bridge 直接交换 | 不经过宿主机 L3 路由转发 |
| **跨节点 Pod** | Pod 同样视为直连，直接 ARP 远端 Pod，帧经 `$PARENT` 进入二层网络到达对端 | 要求节点父接口二层互通，且底层允许多个源 MAC；不经过本节点默认网关 |
| **宿主机** | 宿主机通过子接口 `xnet` 与本地 Pod 通信 | **切勿**用父接口 `$PARENT` 的 IP 代替 `xnet` IP 验证 Pod 与宿主机互通（macvlan 限制） |
| **ClusterIP (Service)** | ServiceCIDR 不在 `/21` 内 → 经默认网关 `xnet` 进入宿主机 Netfilter → `kube-proxy` 执行 DNAT/SNAT | 依赖与节点相同后端的 iptables 模式 `kube-proxy` |
| **集群外部地址** | 经默认网关 `xnet` 进入宿主机 → 宿主机按路由表选出口 → 若从 `$PARENT` 出站则由 XNet 做 SNAT | 若实际出口网卡不是 `$PARENT`，需额外配置出口 SNAT 或回程路由 |

---

## 3. 工作原理拆解

### 3.1 `xnetd` Agent：准备宿主机接口与 NAT 规则

Agent 启动后的执行顺序如下（详见 [`internal/agent/agent.go`](../internal/agent/agent.go) 与 [`cmd/xnetd/options.go`](../cmd/xnetd/options.go)）：

1. **获取网络配置**
   - 从 `kube-system/kubeadm-config` 读取 `networking.podSubnet` 和 `serviceSubnet`。
   - 按 `NODE_NAME`（未设置时回退主机名）仅监听本节点的 `spec.podCIDR`。
   - 若通过命令行显式传入 `-pod-cidr` / `-node-cidr` / `-service-cidr`，则跳过 Kubernetes API。
   - 父接口由 `-stick-cni-master` 指定，省略时自动取 IPv4 默认路由所在接口。
2. **创建宿主机 `xnet` 接口**（[`internal/datapath/device.go`](../internal/datapath/device.go)）
   - 开启宿主机 IPv4 转发，清理残留的旧 `xnet` 设备。
   - 在父接口下创建 `macvlan`（`bridge` 模式）子接口 `xnet`，并开启混杂模式（`PROMISC`）：
     ```go
     attrs := netlink.NewLinkAttrs()
     attrs.Name = deviceName
     attrs.ParentIndex = master.Attrs().Index
     if conf.Master.Type == "macvlan" {
         link := &netlink.Macvlan{LinkAttrs: attrs, Mode: mapMacvlanMode(conf.Master.Mode)}
         if err := netlink.LinkAdd(link); err != nil {
             return err
         }
         return netlink.SetPromiscOn(link)
     }
     ```
   - 配置 IP（如 `172.24.0.1/21`）并置 `UP`。内核会自动生成集群 PodCIDR 的直连路由（`172.24.0.0/21 dev xnet proto kernel scope link`）。
   - Agent **不安装**远端 host-gw 路由，也不修改 `$PARENT` 自身的 IP 或默认路由。
3. **配置 iptables NAT 规则**（[`internal/datapath/iptables.go`](../internal/datapath/iptables.go)）
   - 按前文示例 CIDR 展开，Agent 会在 `nat` 表中维护两条自定义链（仅展示规则结构，无需手工执行）：
     ```bash
     # 1. Service 标记：从 xnet 进来的本节点 Pod -> ClusterIP，在 DNAT 前跳入 kube-proxy 标记链
     -A PREROUTING -j XNET-PREROUTING
     -A XNET-PREROUTING -s 172.24.0.0/24 -d 172.23.0.0/24 -i xnet -j KUBE-MARK-MASQ

     # 2. 出口 SNAT：伪装经父接口出站的非 Pod、非 Service 流量
     -A POSTROUTING -j XNET-POSTROUTING
     -A XNET-POSTROUTING -s 172.24.0.0/24 -o "$PARENT" ! -d 172.24.0.0/21 \
         -m addrtype ! --src-type LOCAL -m conntrack ! --ctorigdst 172.23.0.0/24 -j MASQUERADE
     ```
   - **为什么把 `XNET-PREROUTING` 插在链首？** Agent 使用 `InsertUnique(..., "PREROUTING", 1, ...)`，确保报文在被 `kube-proxy` DNAT 改写目的 IP 之前匹配到 ClusterIP，交给已有的 `KUBE-MARK-MASQ` 打标，从而让 `kube-proxy` 统一完成后续 SNAT，确保后端回包经过宿主机。XNet 自身不维护 mark 值、策略路由或 Service DNAT。
   - **出口 SNAT 的三个排除条件**：
     - `! -d 172.24.0.0/21`：访问集群内 Pod 不做 SNAT。
     - `! --src-type LOCAL`：排除宿主机本地发出的流量（如 `xnet` 自身 IP）。
     - `! --ctorigdst 172.23.0.0/24`：按 conntrack 的**原始目的地址**排除已被 DNAT 的 Service 连接。
4. **原子发布与生命周期管理**
   - 仅当宿主机数据面全部就绪后，才[原子写入](../internal/subnet/file.go) `/run/xnet/subnet.json`。
   - 样例 DaemonSet 在首次发布后将 `xnet` 二进制和 `10-xnet.conflist` 复制到宿主机（conflist 中的 `portmap` 为独立插件，非 XNet 的 Service 实现）。
   - 运行中本节点 PodCIDR 变更或丢失时，Agent 会报错退出，不在线重建。
   - 退出时：自动清理已发布文件、已安装的 CNI 文件、`xnet` 接口及 XNet 的 NAT 链。

### 3.2 `xnet` CNI：委托建网卡与地址管理

容器运行时调用 `xnet` 时的流程如下（详见 [`cmd/xnet/cni.go`](../cmd/xnet/cni.go) 与 [`cmd/xnet/delegate.go`](../cmd/xnet/delegate.go)）：

1. **生成委托配置**：`cmdAdd` 读取 stdin 与 `/run/xnet/subnet.json`，由 `genDelegateInfo` 构造如下配置（以 `$PARENT=eth0` 为例）：
   ```json
   {
     "cniVersion": "1.0.0",
     "name": "xnet-net",
     "type": "macvlan",
     "master": "eth0",
     "mode": "bridge",
     "ipam": {
       "type": "host-local",
       "ranges": [[{
         "subnet": "172.24.0.0/21",
         "rangeStart": "172.24.0.2",
         "rangeEnd": "172.24.0.255",
         "gateway": "172.24.0.1"
       }]],
       "routes": [{"dst": "0.0.0.0/0"}]
     }
   }
   ```
2. **创建接口与路由**：通过 `invoke.DelegateAdd` 调用标准 `macvlan` 插件，由其在 Pod netns 内建接口并调用 `host-local` 分配 IP。默认路由 `0.0.0.0/0` 未显式指定 `gw`，标准插件会自动使用 IPAM 的 `gateway`，生成 `default via 172.24.0.1 dev eth0`（无额外 ServiceCIDR 路由）。
3. **ARP 行为**：`172.24.0.1` 是宿主机 `xnet` 的真实 IP，Pod 通过标准动态 ARP 获取其 MAC；Agent 不启用 proxy ARP，CNI 也不写入任何静态邻居。
4. **缓存、`DEL` 与 `CHECK`**：
   - `ADD` 在委托调用前，按容器 ID 将委托配置缓存至 `/var/lib/cni/xnet`（默认目录）。
   - `DEL` 直接依据该缓存委托删除网卡并释放 IP，不依赖当前的 `subnet.json`；若委托删除失败，保留缓存供下次重试。
   - `CHECK` 当前直接返回成功，不核查实际网络状态。

---

## 4. 排查与验证指南

在可回滚的测试节点上，可按以下顺序核对状态：

### 宿主机侧检查

```bash
# 1. 检查 xnet 是否为 macvlan bridge 且开启了 PROMISC
ip -d link show dev xnet

# 2. 检查 xnet 地址（应为集群掩码，如 /21）与内核生成的直连路由
ip -4 addr show dev xnet
ip -4 route show dev xnet

# 3. 检查 XNet 安装的 PREROUTING 与 POSTROUTING 规则
iptables -t nat -S
```

### Pod 内部检查

```bash
# 1. 默认路由应指向本节点 xnet 地址（如 default via 172.24.0.1 dev eth0）
ip -4 route

# 2. 访问网关后，应能看到动态学习到的 ARP 邻居项
ip neigh show dev eth0
```

---

## 5. 验证状态与注意事项

- **自动化验证现状**：[单机 Agent 冒烟脚本](development.md#单机-xnetd-测试脚本)已覆盖配置发布、接口创建、NAT 规则及退出清理，但**尚未覆盖**真实 Pod / Service 连通性。
- **底层网络限制**：云环境或严格端口安全的交换机往往禁用单网口多 MAC，若遇到跨节点二层不通，请优先考虑 [IPvLAN L2](ipvlan-l2.md) 或 [IPvLAN L3S](ipvlan-l3s.md)。
- **多出口场景**：如果节点访问外网的默认出口不是 `$PARENT`，XNet 的出口 SNAT 规则不会命中，需自行配置出口 SNAT 或上游回程路由。
