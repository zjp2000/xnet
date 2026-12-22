# 数据面详解：IPvLAN L3S

> **一句话定位**：节点路由型数据面——Pod 只把**本节点 PodCIDR** 当作直连网段，其余流量统一走无网关默认路由；跨节点通过宿主机 `host-gw` 路由直连转发，无需虚拟网关、静态邻居或 TC 重定向。

| 配置项 | 值 |
| --- | --- |
| **部署清单** | [`examples/k8s/xnet.yaml`](../examples/k8s/xnet.yaml) |
| **父接口参数** | `-master-interface=eth0`（省略时自动发现） |
| **跨节点要求** | 所有节点的**首个 IPv4 InternalIP** 必须在父接口 `$PARENT` 上直接可达，且各节点 PodCIDR 互不重叠 |
| **内核要求** | 开启 `CONFIG_IPVLAN_L3S` 及相应 conntrack / NAT 支持 |

> [!NOTE]
> **为什么是 `l3s` 而不是普通 `l3`？**
> 对发往 Pod 的入站包，普通 IPvLAN L3 在进入 IP 层前就切换到 Pod 子接口，绕过宿主机的入站 Netfilter。**L3S** 则让宿主机的 conntrack 同时看到出站包和入站回包，从而支持出口 SNAT 和 kube-proxy 的 Service NAT。因此 XNet 固定使用 L3S，不提供普通 L3 或其他模式的实现。

---

## 1. 网络拓扑与地址规划

**Pod 和宿主机 `xnet` 都使用本节点 PodCIDR 的掩码（如 `/24`）**，而非集群掩码（`/21`）。所有 IPvLAN 子接口均与父接口共享 MAC，通过 IPv4 目的地址区分流量。

### 双节点示例拓扑

假设集群 PodCIDR 为 `172.24.0.0/21`、ServiceCIDR 为 `172.23.0.0/24`，父接口记为 `$PARENT`：

| 项目 | Node A | Node B |
| --- | --- | --- |
| **父接口直达 IPv4 InternalIP** | `192.0.2.101` | `192.0.2.102` |
| **节点 PodCIDR** | `172.24.0.0/24` | `172.24.1.0/24` |
| **宿主机 `xnet` 地址** | `172.24.0.1/24` | `172.24.1.1/24` |
| **Pod 分配范围** | `172.24.0.2 – 172.24.0.254` | `172.24.1.2 – 172.24.1.254` |

> [`NetworkInfo`](../internal/subnet/address.go) 在每个节点网段中保留网络地址（`.0`）、首个可用地址（`.1` 分配给宿主机 `xnet`）以及广播地址（`.255`）。`/30` 仅分配一个 Pod 地址，`/31`、`/32` 被拒绝。

```text
          Node A (192.0.2.101)                              Node B (192.0.2.102)
  ┌───────────────────────────────────┐             ┌───────────────────────────────────┐
  │ Pod A1 (172.24.0.2/24)            │             │ Pod B1 (172.24.1.2/24)            │
  │   route: default dev eth0         │             │   route: default dev eth0         │
  │            │                      │             │            ▲                      │
  │     (IPvLAN L3S)                  │             │     (IPvLAN L3S)                  │
  │            ▼                      │             │            │                      │
  │ 宿主机路由表 (main):               │             │ 宿主机路由表 (main):               │
  │   172.24.0.0/24 dev xnet          │             │   172.24.1.0/24 dev xnet          │
  │   172.24.1.0/24 via 192.0.2.102   │             │   172.24.0.0/24 via 192.0.2.101   │
  │     dev $PARENT proto 200         │             │     dev $PARENT proto 200         │
  │            │                      │             │            ▲                      │
  │        [$PARENT] ─────────────────┼─────────────┼────────► [$PARENT]                │
  └───────────────────────────────────┘  底层网络    └───────────────────────────────────┘
                                         (ARP 192.0.2.102, 而非 ARP Pod IP)
```

---

## 2. 流量路径详解

| 流量目的地 | 实际转发路径 | 关键说明 |
| --- | --- | --- |
| **本地 Pod / 宿主机 `xnet`** | 同父接口的 IPvLAN 子接口间按目的 IP 直接交付；宿主机通过 `xnet` 直连路由访问本地 Pod | Pod 不会发 ARP 寻找虚拟网关或远端 Pod |
| **远端 Pod** | Pod 走 `default dev eth0` → 源宿主机命中 `host-gw` 路由 → 经 `$PARENT` 交给对端节点 IP → 对端宿主机交付给本地 Pod | 跨节点保留原始 Pod 源 IP；宿主机在底层仅解析对端节点 IP 的 MAC |
| **集群外部地址** | 交给宿主机按真实路由选出口；若经 `$PARENT` 出站且命中 SNAT 规则，则伪装为节点出口地址 | 若实际出口不是 `$PARENT`，需另配出口 SNAT 或上游回程路由 |
| **ClusterIP (Service)** | Pod 流量进入宿主机 `OUTPUT` 路径，由 `kube-proxy` 做 Service DNAT，再按 Endpoint IP 选路 | XNet 不创建 `XNET-PREROUTING` 或跳入 `KUBE-MARK-MASQ`，也不实现 Service DNAT；若 DNAT 到**本节点 Pod**，触发下述“本地回流 SNAT” |

### IPv4 收发包的 Netfilter 路径

以跨节点 Pod IP 直连为例，`eth0` 指 Pod 内的 IPvLAN 子接口：

```text
发包：Pod TCP/UDP → Pod OUTPUT → Pod POSTROUTING → Pod eth0
      → 源宿主机 OUTPUT → 源宿主机 POSTROUTING → 父网卡发出
收包：父网卡收包 → 目标宿主机 PREROUTING → 目标宿主机 INPUT
      → IPvLAN 将接收设备切换为 Pod eth0 → Pod TCP/UDP
```

- **发包经过两个 `OUTPUT`**：应用先从 Pod netns 发包；IPvLAN 收到子接口的出站包后，在宿主机侧查路由并调用 `ip_local_out()`，因此再走一次宿主机 `OUTPUT`，而不是 `FORWARD`。
- **收包为什么走宿主机 `INPUT`**：L3S 用目标 Pod 子接口在 Pod netns 中查入站路由，发现目的 IP 是本地地址，选择本地交付。查路由并不会改变报文的接收设备，此时仍是宿主机父网卡，所以触发宿主机 `INPUT`。IPvLAN 到 `INPUT` 后段才切换接收设备；报文不会重新进入 IP 收包流程，因此不走 Pod 的 `PREROUTING` 或 `INPUT`。
- **同节点 Pod IP 直连不同**：同父接口的 IPvLAN 子接口之间直接投递，源 Pod 走自己的 `OUTPUT`，目标 Pod 走自己的 `PREROUTING` 和 `INPUT`，不经过宿主机的这些挂点。

内核实现可参考 Linux 6.1 的 [`ipvlan_core.c`](https://github.com/torvalds/linux/blob/v6.1/drivers/net/ipvlan/ipvlan_core.c)（发包）和 [`ipvlan_l3s.c`](https://github.com/torvalds/linux/blob/v6.1/drivers/net/ipvlan/ipvlan_l3s.c)（收包）。

---

## 3. 工作原理拆解

### 3.1 `xnetd` Agent：本地 `xnet` + 远端 `host-gw` 路由

1. **Node Controller 监听全集群 Node**（[`internal/agent/node_controller.go`](../internal/agent/node_controller.go)）
   - 从 `kubeadm-config` 获取集群 PodCIDR 与 ServiceCIDR，按 `NODE_NAME`（或主机名）识别本节点。
   - 使用 Node Informer List/Watch 集群**所有 Node**。启动时从初始快照对账，之后按 Add/Update/Delete 事件只更新对应节点的路由：
     - 远端节点缺少 `spec.podCIDR` 或 IPv4 InternalIP 时自动跳过；有多个 IPv4 InternalIP 时仅取第一个。
     - 启动时若本节点尚未分配 PodCIDR，先撤下旧 `subnet.json` 并等待分配。
   - 若通过命令行显式传入 `-pod-cidr` / `-node-cidr` / `-service-cidr`，则跳过 Kubernetes Watch（不自动下发远端路由，多节点实验时需手工配置）。
2. **创建 `xnet` 接口**（[`internal/datapath/device.go`](../internal/datapath/device.go)）
   - 开启 IPv4 转发，在 `$PARENT` 下创建 `IPVLAN_MODE_L3S` 子接口 `xnet`，配置节点掩码地址（如 `172.24.0.1/24`）并置 `UP`，内核自动安装本节点 PodCIDR 直连路由。
   - **不修改** `$PARENT` 的 IP 或默认路由，**不安装** TC，并精确清理旧版 XNet 自有的 `XNET-PREROUTING`。若同名设备不是 IPvLAN L3S，则拒绝删除并要求先清理旧环境。
3. **协调 `host-gw` 路由**（[`internal/datapath/route.go`](../internal/datapath/route.go)）
   - 为每个有效远端节点在宿主机 IPv4 `main` 路由表写入一条路由（使用协议号 `200` 标识 XNet 所有权，**不是** fwmark，也不增设策略路由表或 `ip rule`）：
     ```go
     routes = append(routes, netlink.Route{
         Dst: dst, Gw: gw, LinkIndex: linkIndex, Protocol: hostGWProtocol,
         Table: unix.RT_TABLE_MAIN, Type: unix.RTN_UNICAST, Family: unix.AF_INET,
     })
     ```
     在 Node A 和 Node B 上的实际路由效果：
     ```text
     # Node A
     172.24.1.0/24 via 192.0.2.102 dev $PARENT proto 200
     # Node B
     172.24.0.0/24 via 192.0.2.101 dev $PARENT proto 200
     ```
   - **安全校验与冲突保护**：
     - 校验远端 CIDR 位于集群 PodCIDR 内、各节点网段互不重叠、下一跳为有效单播 IPv4 且不在 PodCIDR 内；`RouteAdd` 由内核校验下一跳是否可经 `$PARENT` 直达（实际底层连通性与 ARP 仍需现场验证）。
     - 增量同步：保留仍匹配的路由，删除失效的 `proto 200` 路由，补充新增路由。
     - **绝不覆盖**：若发现其他组件已安装了同前缀或更具体的路由，Agent 会直接报错退出。
4. **发布与更新收敛**
   - 本机数据面和远端路由就绪后，才原子发布 `/run/xnet/subnet.json`（样例清单首次发布后安装 CNI 文件）。启用 NetworkPolicy 时，还会等待策略控制器完成首轮 nftables 下发。
   - 仅远端节点信息变动时，只增量同步路由，不重建 `xnet`。
   - 运行中本节点 PodCIDR 变更或丢失时，Agent 会报错退出，不在线重建。退出时清理配置文件、已安装的 CNI 文件、`xnet`、XNet NAT 链及全部 `proto 200` 路由。

### 3.2 `xnet` CNI：委托配 IP + 安装无网关默认路由

1. **委托配 IP（不下发路由）**：[`genDelegateInfo`](../cmd/xnet/delegate.go) 调用标准 `ipvlan`（`mode: l3s`）和 `host-local`。IPAM 的 `subnet` 为本节点 PodCIDR，`gateway` 字段虽填入本节点 `xnet` IP，但 XNet **不让 IPAM 下发任何路由**，该 IP 并非实际下一跳。
2. **安装无网关默认路由**：委托 `ADD` 成功后，[`configurePodDefaultRoute`](../cmd/xnet/route.go) 进入 Pod netns，按 `args.IfName` 添加 `scope link` 默认路由（不指定 `Gw`），并同步修正返回给运行时的 CNI 结果（清空 IPAM `Gateway`）：
   ```go
   dst := net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
   err = ns.WithNetNSPath(args.Netns, func(_ ns.NetNS) error {
       link, err := netlink.LinkByName(args.IfName)
       if err != nil {
           return err
       }
       return netlink.RouteAdd(&netlink.Route{Dst: &dst, LinkIndex: link.Attrs().Index, Scope: netlink.SCOPE_LINK})
   })
   // 省略错误处理；将内核中的路由同步到返回给运行时的 CNI 结果
   for _, ipc := range res.IPs {
       ipc.Gateway = nil
   }
   scope := int(netlink.SCOPE_LINK)
   res.Routes = append(res.Routes, &types.Route{Dst: dst, Scope: &scope})
   ```
3. **回滚、`DEL` 与 `CHECK`**：
   - [`cmdAdd`](../cmd/xnet/cni.go) 在委托调用前先持久化配置缓存；若后续默认路由安装、策略登记/等待或结果输出失败，先清理策略登记，再调用委托 `DEL` 回滚接口与 IPAM（登记清理或回滚失败则保留缓存供重试）。
   - 正常 `DEL` 按缓存中的原始插件类型和配置清理，不依赖当前 `subnet.json` 或 Agent；当前 `CHECK` 不检查接口、路由或 IPAM 状态。

### 3.3 两条 SNAT 规则（外网出口 + 本地 Service 回流）

[`updateIptables`](../internal/datapath/iptables.go) 在 `nat/POSTROUTING` 挂载 `XNET-POSTROUTING`，Node A 上展开如下：

```bash
# 规则 1 — 外网出口 SNAT：
# 本节点 Pod 经父接口出站，排除目的为 PodCIDR、本机源地址、原始目的为 ServiceCIDR 的连接
-A XNET-POSTROUTING -s 172.24.0.0/24 -o "$PARENT" ! -d 172.24.0.0/21 \
    -m addrtype ! --src-type LOCAL -m conntrack ! --ctorigdst 172.23.0.0/24 -j MASQUERADE

# 规则 2 — 本地 Service Endpoint 回流 SNAT：
# 仅匹配“本节点 Pod -> 本节点 Pod、经 xnet 出站、且 DNAT 前原始目的为 ClusterIP”的连接
-A XNET-POSTROUTING -s 172.24.0.0/24 -d 172.24.0.0/24 -o xnet \
    -m conntrack --ctorigdst 172.23.0.0/24 -j MASQUERADE
```

#### 为什么必须有规则 2（本地 Service 回流 SNAT）？

看一个同节点访问 ClusterIP 的场景：Pod A1 (`172.24.0.2`) 访问 ClusterIP `172.23.0.10`，后端恰好是同节点的 Pod A2 (`172.24.0.3`)：

```text
  [请求] Pod A1 (172.24.0.2) ──► dst=172.23.0.10
           │
           ▼ 宿主机 OUTPUT (kube-proxy DNAT): dst 改为 172.24.0.3
           ▼ 宿主机 xnet POSTROUTING (规则 2 SNAT): src 改为 172.24.0.1 (xnet IP)
           │
           ▼
         Pod A2 (172.24.0.3) 收到 src=172.24.0.1 → 回包自然发回宿主机 xnet
           │
           ▼ 宿主机 conntrack 反向转换 (src 恢复为 172.23.0.10, dst 恢复为 172.24.0.2)
           │
  [响应] Pod A1 收到来自 172.23.0.10 的合法响应 ✓
```

- **如果没有规则 2**：Pod A2 收到源 IP 为 `172.24.0.2` 的报文，由于同在 `$PARENT` 下的 IPvLAN 子接口之间可直接交付，回包可能绕过宿主机 conntrack 直接回到 Pod A1；Pod A1 看到的是来自 `172.24.0.3` 而非 `172.23.0.10` 的包，TCP 建连失败。
- **为什么不影响普通流量**：规则 2 通过 `--ctorigdst 172.23.0.0/24` 精准识别 DNAT 前访问 ClusterIP 的连接，因此普通同节点 Pod 直连和跨节点 Endpoint 访问均不受影响。

---

## 4. 排查与验证指南

### Pod 内部检查

以 Node A 上的 Pod（`172.24.0.2/24`）为例：

```bash
# 确认设备模式及掩码为本节点 /24（而非集群 /21）
ip -d link show eth0
ip -4 addr show dev eth0

# 确认默认路由无 via，且不依赖静态网关邻居
ip -4 route
# 预期输出：
# default dev eth0 scope link
# 172.24.0.0/24 dev eth0 proto kernel scope link src 172.24.0.2
```

### 宿主机侧检查

```bash
# 1. 检查本节点 PodCIDR 直连路由
ip -4 route show dev xnet

# 2. 检查 XNet 管理的全部远端 host-gw 路由
ip -4 route show proto 200

# 3. 检查 XNet 的两条 SNAT 规则
iptables -t nat -S
```

> [!TIP]
> **跨节点不通排查顺序**：先确认对端节点的 IPv4 InternalIP 能否经本节点 `$PARENT` 直接可达，再双向检查 `ip -4 route show proto 200` 是否齐全。

---

## 5. 验证状态与注意事项

- **已通过的双节点隔离测试**：[双节点 IPvLAN L3S 测试脚本](development.md#双节点-ipvlan-l3s-测试脚本)已覆盖真实 `xnetd` + `xnet` CNI `ADD`/`DEL`、同/跨节点 Pod 互通、外网 SNAT、模拟 `OUTPUT` DNAT 到本地/远端后端，以及路由冲突时的 `ADD` 回滚。
- **历史真实集群冒烟**：重构前曾验证[策略启用时的 Pod 直连及 kube-proxy ClusterIP](network-policy.md#验证与停用)；本次重构尚未做真实集群 E2E。
- **尚未验收的范围**：NodePort、HostPort、非 Pod Endpoint 及节点重启。
- **旧版本迁移**：不可直接滚动升级旧数据面，请按[迁移指南](development.md#旧版本迁移)先清理已有 Pod 和宿主机旧资源。
