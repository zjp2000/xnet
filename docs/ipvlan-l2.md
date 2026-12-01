# 数据面详解：IPvLAN L2

> **一句话定位**：所有 Pod 与宿主机 `xnet` **共享父接口的 MAC 地址**（按 IP 区分目标），绕过底层单网口多 MAC 限制；通过“**Pod 静态邻居 + 父接口 TC 重定向**”将访问 Service 和外网的流量导回宿主机 `xnet` 处理。

| 配置项 | 值 |
| --- | --- |
| **部署清单** | [`script/kube-deploy/xnet-ipvlan.yaml`](../script/kube-deploy/xnet-ipvlan.yaml) |
| **关键启动参数** | `-stick-cni-type=ipvlan -stick-cni-mode=l2` |
| **跨节点要求** | 节点父接口处于**同一二层网络**（共享父接口 MAC，无需底层支持多 MAC） |
| **内核要求** | 支持 IPvLAN L2 与 TC `cls_flower`，且容器镜像与宿主机使用相同的 iptables 后端 |
| **与其他模式对比** | [macvlan bridge](macvlan-bridge.md)（独立 MAC + 真实网关） · [IPvLAN L3S](ipvlan-l3s.md)（无虚拟网关、无 TC，host-gw 路由） |

---

## 1. 核心思路：为什么要引入“虚拟网关 + TC 重定向”？

与 [macvlan bridge](macvlan-bridge.md) 不同，IPvLAN L2 下的两个网关 IP **并不绑定在任何真实网卡上**：

1. **Pod 内写死静态邻居**：`xnet` CNI 在 Pod 中添加两条静态 ARP（`NUD_PERMANENT`），指向虚拟默认网关与虚拟 Service 网关，并分别赋予约定的虚拟目的 MAC。
2. **父接口 TC 拦截并重定向**：Pod 发往 Service 或集群外部的帧离开父接口（`$PARENT`）的 `egress` 时，被 `xnetd` 安装的 TC filter 拦截，通过 `mirred ingress redirect` 重新注入宿主机 `xnet` 的 `ingress`，再进入宿主机协议栈做路由、`kube-proxy` DNAT 或出口 SNAT。

```text
  Pod (172.24.0.2/21)
    │
    │ 1. 查路由 + 静态邻居：
    │    - 去 Service ──► 虚拟 Service 网关 (172.24.7.253)
    │    - 去集群外部  ──► 虚拟默认网关 (172.24.7.254 → MAC 02:00:00:00:00:fe)
    ▼
  $PARENT (TC egress)
    │
    │ 2. TC filter 命中：
    │    - prio 40000 (u32):    目的 IP ∈ ServiceCIDR
    │    - prio 40001 (flower): 目的 MAC == 02:00:00:00:00:fe
    │    动作：mirred ingress redirect dev xnet
    ▼
  宿主机 xnet (ingress) ──► PREROUTING (KUBE-MARK-MASQ / DNAT) ──► 宿主机路由表 ──► 真实下一跳出站
```

> [!TIP]
> **为什么宿主机再从 `$PARENT` 发出去时不会死循环？**
> 默认网关的 `flower` 规则匹配的是**虚拟 MAC**（`02:00:00:00:00:fe`），而不是外部 IP 段。报文进入宿主机路由后再次从 `$PARENT` 发往外网时，封装的是真实物理网关的 MAC，因此不会再次触发该规则。

---

## 2. 地址与虚拟下一跳规划

以集群 PodCIDR `172.24.0.0/21`、本节点 PodCIDR `172.24.0.0/24`、ServiceCIDR `172.23.0.0/24` 为例：

| 项目 | 示例值 | 说明 |
| --- | --- | --- |
| **宿主机 `xnet`** | `172.24.0.1/21` | 真实地址；宿主机通过它访问本地 Pod，**不是** Pod 的默认网关 |
| **Pod 分配范围** | `172.24.0.2 – 172.24.0.255` | 从本节点网段分配，使用**集群掩码 `/21`**（本段 `.255` 不是集群广播地址） |
| **虚拟默认网关** | `172.24.7.254` → `02:00:00:00:00:fe` | 全集群统一；目的 MAC 是 TC `flower` 的匹配键 |
| **虚拟 Service 网关** | `172.24.7.253` → `08:60:83:00:00:00` | 全集群网关 IP 统一；MAC 可通过 `-ipvlan-neigh-mac` 修改（TC 该路径按目的 IP 匹配，不依赖此 MAC） |

> [!NOTE]
> [`NetworkInfo`](../internal/subnet/address.go) 会将集群广播地址（`.255`）前的两个地址保留给虚拟网关。
> 持有集群**末段**（如 `172.24.7.0/24`）的节点，其 `xnet` 使用 `172.24.7.0/21`，Pod 仅分配 `172.24.7.1 – 172.24.7.252`；`.253`、`.254` 和广播地址 `.255` 均不会进入 IPAM 地址池。

---

## 3. 流量路径详解

| 流量目的地 | 实际转发路径 | 关键前提 / 注意事项 |
| --- | --- | --- |
| **同节点 Pod** | 目的在 `/21` 直连网段内，由 IPvLAN L2 直接在节点内交付 | 不经过虚拟网关与 TC |
| **跨节点 Pod** | 同样视为二层直连，通过动态 ARP 解析并通过 `$PARENT` 跨节点互通 | 依赖父接口处于共同二层网络，Agent 不配置跨节点路由 |
| **宿主机** | 宿主机通过子接口 `xnet` 与本地 Pod 通信 | 不能假定父接口 `$PARENT` 自身 IP 能与子接口直接互通 |
| **ClusterIP (Service)** | Pod 走虚拟 Service 网关 → `$PARENT` egress `u32` 重定向至 `xnet` ingress → `XNET-PREROUTING` 跳入 `KUBE-MARK-MASQ` → `kube-proxy` 执行 DNAT/SNAT | 依赖 iptables 模式 `kube-proxy`；XNet 不自己设置 mark 值或策略路由 |
| **集群外部地址** | Pod 走虚拟默认网关 → `$PARENT` egress `flower` 按目的 MAC 重定向至 `xnet` ingress → 宿主机路由转发 → 经 `$PARENT` 出站时由 `XNET-POSTROUTING` 做 `MASQUERADE` | 排除目的为 PodCIDR、本机源地址（`! --src-type LOCAL`）及原始目的为 ServiceCIDR（`! --ctorigdst`）的流量；非 `$PARENT` 出站需另配 SNAT/回程路由 |

---

## 4. 工作原理拆解

### 4.1 `xnetd` Agent：建接口、装 TC、配 NAT

1. **获取配置**：[`agent.Run`](../internal/agent/agent.go) 从 `kubeadm-config` 获取集群 PodCIDR 与 ServiceCIDR，仅监听本节点 `spec.podCIDR`（显式传入三个 CIDR 时跳过 Kubernetes）。父接口由 `-stick-cni-master` 指定，省略时取默认路由接口。
2. **创建 `xnet` 接口**：[`UpdateXNetDev`](../internal/datapath/device.go) 开启 IPv4 转发，清理旧设备，创建 `IPVLAN_MODE_L2` 子接口 `xnet`，配置 `/21` 地址并置 `UP`（内核自动生成集群 PodCIDR 直连路由，不安装 host-gw 路由）。
3. **安装父接口 TC 重定向**（**仅 IPvLAN L2 模式调用** [`updateTC`](../internal/datapath/tc.go)）：
   - 在 `$PARENT` 上复用或添加 `clsact` qdisc，并在 `egress` 方向按优先级安装两条 IPv4 filter，动作均为 `mirred ingress redirect dev xnet`：

   | 优先级 | 分类器 | 命中条件 |
   | --- | --- | --- |
   | `40000` | `u32` | IPv4 报文头偏移 16 字节处的目的 IP 属于 `ServiceCIDR`（与目的 MAC 无关） |
   | `40001` | `flower` | 以太网目的 MAC 等于 `02:00:00:00:00:fe`（虚拟默认网关 MAC） |

   `flower` 规则安装的关键代码片段：
   ```go
   redirect := netlink.NewMirredAction(link.Attrs().Index)
   redirect.MirredAction = netlink.TCA_INGRESS_REDIR

   // filter 为已安装的 Service u32 规则，挂载在父接口的 tcEgress 上
   mac, _ := net.ParseMAC(subnet.IPvlanDefaultGatewayMAC)
   attrs := filter.FilterAttrs
   attrs.Priority = tcDefaultPriority
   if err := netlink.FilterAdd(&netlink.Flower{
       FilterAttrs: attrs,
       DestMac:     mac,
       Actions:     []netlink.Action{redirect},
   }); err != nil {
       return fmt.Errorf("redirect default gateway traffic: %w", err)
   }
   ```
4. **安装 NAT 规则与发布配置**：
   - 在 `nat` 表安装 `XNET-PREROUTING`（首次安装插在链首，`-i xnet -s 本节点PodCIDR -d ServiceCIDR -j KUBE-MARK-MASQ`）和 `XNET-POSTROUTING`（出口 `MASQUERADE`）。详见 [`internal/datapath/iptables.go`](../internal/datapath/iptables.go)。
   - 数据面全部就绪后，才原子发布 `/run/xnet/subnet.json`；样例清单在首次发布后复制 CNI 二进制与 conflist。
   - **变更与退出清理**：运行中本节点 PodCIDR 变更或丢失时，Agent 会报错退出，不在线重建。退出时清理文件、`xnet` 设备与 XNet NAT 链，TC 清理**仅删除**符合 XNet 特征且指向该 `xnet` 的 filter，保留可能被其他组件共用的 `clsact`。

### 4.2 `xnet` CNI：委托建网卡、配路由与静态邻居

1. **委托创建网卡与路由**：[`genDelegateInfo`](../cmd/xnet/delegate.go) 生成标准 `ipvlan`（`mode: l2`）委托配置，由 `host-local` 从集群 PodCIDR 中划出本节点区间分配地址，并下发两条路由（默认路由使用 IPAM 返回的虚拟默认网关，Service 路由指向虚拟 Service 网关）：
   ```go
   rtes = append(rtes, types.Route{Dst: net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}})
   // ipvlan 分支（svcNet 已解析）：
   rtes = append(rtes, types.Route{Dst: *svcNet, GW: ipvlanSvcGW})
   ```
2. **写入静态邻居**：委托 `ADD` 成功后，[`updateNeigh`](../cmd/xnet/neigh.go) 进入 Pod netns，为两个虚拟网关写入 IPv4 `NUD_PERMANENT` 邻居项，避免 Pod 对这两个不存在的 IP 发起无结果的 ARP（访问同网段其他 Pod 仍走正常动态 ARP）：
   ```go
   neigh := &netlink.Neigh{
       LinkIndex:    iflink.Attrs().Index,
       Family:       syscall.AF_INET,
       State:        netlink.NUD_PERMANENT,
       IP:           ip,
       HardwareAddr: hw,
   }
   err = netlink.NeighAdd(neigh)
   ```
3. **缓存、`DEL` 与 `CHECK`**：`ADD` 前先缓存委托配置；`DEL` 按缓存调用标准插件清理接口并释放 IP，失败时保留缓存供重试；`CHECK` 为空实现。

---

## 5. 排查与验证指南

### Pod 内部预期状态

以 Pod `172.24.0.2/21` 为例，检查路由与邻居表：

```bash
# 查看路由
ip -4 route
# 预期输出：
# default via 172.24.7.254 dev eth0
# 172.23.0.0/24 via 172.24.7.253 dev eth0
# 172.24.0.0/21 dev eth0 proto kernel scope link src 172.24.0.2

# 查看邻居表
ip neigh show dev eth0
# 预期输出：
# 172.24.7.253 lladdr 08:60:83:00:00:00 PERMANENT
# 172.24.7.254 lladdr 02:00:00:00:00:fe PERMANENT
```

> [!TIP]
> 如果路由存在，但虚拟网关在 `ip neigh` 中显示 **`INCOMPLETE`**，说明 CNI 未能正确写入静态邻居——请排查 CNI 执行日志，**不要**去物理网络上寻找这两个虚拟网关 IP。

### 宿主机侧检查

```bash
# 检查两条 TC egress 规则及报文命中计数（将 $PARENT 替换为实际父接口名）
tc -s filter show dev "$PARENT" egress

# 检查 XNet 的 PREROUTING mark 链与 POSTROUTING SNAT 链
iptables -t nat -S
```

---

## 6. 已知限制与注意事项

> [!WARNING]
> **当前实现的两处已知局限**
> 1. [`cmdAdd`](../cmd/xnet/cni.go) 目前**不会**将 `updateNeigh` 写入静态邻居的错误返回给容器运行时。
> 2. `updateNeigh` 当前固定查找 `eth0`，未使用运行时传入的 `args.IfName`。
> 因此，CNI `ADD` 返回成功并不保证两个虚拟下一跳均已正确生效，排障时务必在 Pod 内核对 `ip neigh`。

- **存量 Pod 升级**：从旧版本升级到包含静态默认网关邻居的版本后，需重建缺少该静态邻居的存量 Pod。
- **模式互斥**：同一父接口不可同时运行 IPvLAN L2 和 L3S；切换前必须先清理已有 Pod 和旧数据面。
- **自动化验证现状**：[单机 Agent 冒烟脚本](development.md#单机-xnetd-测试脚本)仅验证设备、TC、NAT 规则与退出清理，尚未验证真实 Pod / Service 连通性。
