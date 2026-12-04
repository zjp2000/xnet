# NetworkPolicy 指南（IPvLAN L3S，实验性）

> **一句话定位**：为 XNet IPvLAN L3S（IPv4）提供可选的 Kubernetes `NetworkPolicy` 隔离能力——通过宿主机与 Pod 双侧的独立 nftables 表（`inet xnet_policy`）拦截所有 Pod 流量，**不替换**现有 iptables NAT 和 `kube-proxy`。

| 项目 | 说明 |
| --- | --- |
| **默认状态** | **Helm 默认开启**；普通 YAML 清单关闭，可用专用 Kustomize 覆盖清单启用 |
| **适用数据面** | 仅支持 XNet 的 **IPv4 [IPvLAN L3S](ipvlan-l3s.md)** |
| **底层实现** | 独立原生 nftables 表 `inet xnet_policy`（动态写入内核，不落盘 `/etc/nftables.conf`） |
| **部署入口** | [Helm Chart](../charts/xnet/) 或 [Kustomize 覆盖清单](../examples/k8s/l3s-network-policy/kustomization.yaml) |
| **额外权限** | `xnetd` 需额外授予 `SYS_ADMIN` 及只读 RBAC；业务 Pod 须满足严格安全约束 |

> [!WARNING]
> 本功能处于**实验阶段**，请先在可回滚的测试集群验证，**不要直接将其作为生产环境的隔离边界**。

## 目录

- [工作原理：宿主机与 Pod 双侧规则](#工作原理宿主机与-pod-双侧规则)
- [从 YAML 到 nftables：三个递进示例](#从-yaml-到-nftables三个递进示例)
- [启用条件与安全要求](#启用条件与安全要求)
- [部署与运行行为](#部署与运行行为)
- [规则查看与排障](#规则查看与排障)
- [已支持的语义与已知限制](#已支持的语义与已知限制)
- [验证与停用](#验证与停用)

---

## 工作原理：宿主机与 Pod 双侧规则

在 IPvLAN L3S 模式下，**同一张宿主机防火墙表无法覆盖全部流量**：同节点上共享父接口的 Pod 直连时，数据包会由 IPvLAN 驱动直接投递，**完全绕过宿主机的 `INPUT`、`FORWARD` 和 `OUTPUT`**；而跨节点、外部访问及 Service（ClusterIP）流量则会经过宿主机网络栈。

因此，XNet 在**宿主机**和**每个受管 Pod 的 Linux 网络命名空间（netns）**中，各自维护一张名为 `inet xnet_policy` 的 nftables 表，分工拦截不同路径的流量：

```text
             Node A (宿主机 netns)                                    Node B (宿主机 netns)
  ┌────────────────────────────────────────────┐           ┌────────────────────────────────────────┐
  │  table inet xnet_policy (宿主机表)           │           │  table inet xnet_policy (宿主机表)       │
  │    host_out (output) ──► outgoing ──► out_NS│           │    host_in (input) ──► incoming ──► in_NS│
  │                       └► incoming ──► in_NS│           │    host_fwd (forward) ┘                  │
  │    (跨节点 / 外部流量 / ClusterIP)           │           │    (跨节点入站 / 转发流量)                │
  └───────────▲──────────────────────┬─────────┘           └───────────────────▲────────────────────┘
              │                      │ 跨节点 (经父接口)                         │
     跨节点 / ClusterIP              └─────────────────────────────────────────┘
              │
  ┌───────────┴──────────────┐      同节点 IPvLAN 直投 (绕过宿主机 Netfilter)     ┌──────────────────────────┐
  │ Pod A1 (独立 netns)       │ ──────────────────────────────────────────────► │ Pod A2 (独立 netns)       │
  │ table inet xnet_policy   │                                                 │ table inet xnet_policy   │
  │   pod_out ──► outgoing   │                                                 │   pod_in ──► incoming    │
  └──────────────────────────┘                                                 └──────────────────────────┘
```

> [!NOTE]
> **理解表与术语的三个前提**
> - **同名不共享**：宿主机与每个 Pod 的 `inet xnet_policy` 各自隔离在不同的 Linux netns 中（同 Pod 内各容器共享同一 netns，这与 Kubernetes `Namespace` 资源无关）。在宿主机执行 `nft` 只能看到宿主机表。
> - **纯内存动态下发**：规则由 `xnetd` 通过 `nft -f -` 实时提交到内核，不写入 `/etc/nftables.conf`。Pod 销毁时其表随之消失；节点重启后由 `xnetd` 重新安装。
> - **「本节点 Pod 地址池」**：指 IPAM 实际分配给 Pod 的地址范围，不包含网络地址、宿主机 `xnet` 接口 IP 和广播地址。

### 四类流量的实际检查路径

下表只列执行 NetworkPolicy 的检查点，不是报文经过的所有挂点。跨节点包也会经过源 Pod 的 `OUTPUT`，但 Egress 策略由源宿主机检查；目标节点的 `PREROUTING` 也在收包路径上，但 XNet 不在该挂点安装策略链。完整路径见 [IPv4 收发包的 Netfilter 路径](ipvlan-l3s.md#ipv4-收发包的-netfilter-路径)。

| 流量类型 | 实际经过的检查点 | 关键说明 |
| --- | --- | --- |
| **同节点 Pod IP 直连** | 源 Pod `pod_out`（Egress）→ 目标 Pod `pod_in`（Ingress） | IPvLAN 直投，宿主机表不参与 |
| **跨节点 Pod IP 直连** | 源宿主机 `host_out`（Egress）→ 目标宿主机 `host_in`（Ingress） | 目标节点先走宿主机 `INPUT`，再切换到 Pod 子接口，不再走目标 Pod 的 `INPUT` |
| **ClusterIP → 本节点后端** | `kube-proxy` 在宿主机 `OUTPUT` 做 DNAT → 源宿主机 `host_out` 依次检查 Egress 与 Ingress → XNet 在 `POSTROUTING` 做回流 SNAT | 检查时源 IP 仍是原始 Pod IP，目的已是后端 Pod IP 和 `targetPort` |
| **ClusterIP → 远端节点后端** | 源宿主机 `host_out` 在 DNAT 后检查 Egress → 目标宿主机 `host_in` 检查 Ingress | 若 `kube-proxy` 额外做了 SNAT，目标节点看到的是改写后的源 IP，无法保证继续按原始源 Pod 标签匹配 |

> [!TIP]
> **Service 端口匹配的是 `targetPort`**：例如 Service 暴露 `port: 8090`、后端容器监听 `targetPort: 8080`，因为策略检查位于 DNAT 之后，XNet 实际匹配的是后端的 `8080`，而非 Service 的 `8090`。

### 宿主机侧与 Pod 侧的链结构

所有基础链均使用 `type filter`、`priority filter`（`0`）、`policy accept`，只将命中条件的 Pod 流量送入策略链，不干扰节点其他正常流量：

#### 1. 宿主机表（按 IP 分派到 Kubernetes Namespace 策略链）

| 基础链 | Netfilter 挂点 | 触发条件与动作 |
| --- | --- | --- |
| `host_in` | `input` | 目的 IP 在本节点 Pod 地址池 → `jump incoming`（检查目标 Pod Ingress） |
| `host_fwd` | `forward` | 目的 IP 在本节点 Pod 地址池 → `jump incoming`（覆盖宿主机实际走三层转发的路径） |
| `host_out` | `output` | ① 源 IP 在本节点 Pod 地址池且目的非本机地址 → `jump outgoing`（检查源 Pod Egress）<br>② 若源、目的均在本节点 Pod 地址池 → 再 `jump incoming`（检查目标 Pod Ingress） |

- **分派机制**：`incoming` 用 `ip daddr vmap @ingress_by_pod_ip`，`outgoing` 用 `ip saddr vmap @egress_by_pod_ip`。校验通过的 Pod IP 映射到其 Namespace 的对应方向策略链（`goto`）；该 Namespace 没有此方向的策略时直接 `return`。校验未通过的 IP 不进入 map，仍落到分派链末尾的 `counter drop`。
- **按标签匹配**：策略链查询 named set。`isolated_ingress_<namespace>` / `isolated_egress_<namespace>` 保存该方向所有策略选中的本地 Pod IP 并集。`target_` 匹配策略选中的 Pod，`peer_` 匹配对端；名称带上 Namespace 或 Namespace 选择器，以及 Pod 选择器。命名端口 set 用 `target_port_` / `peer_port_` 开头，另带协议和端口名。选择器提示可能被截断，末尾的稳定哈希区分提示相同的 set。

#### 2. Pod 侧表（仅针对 XNet 纳管接口，通常为 `eth0`）

| 基础链 | Netfilter 挂点 | 触发条件与动作 |
| --- | --- | --- |
| `pod_in` | `input` | 丢弃该接口上的 IPv6 包；源 IP 在本节点 Pod 地址池 → `jump incoming` |
| `pod_out` | `output` | 丢弃该接口上的 IPv6 包；丢弃源 IP 与登记地址不符的 IPv4 包（防伪造）；目的 IP 在本节点 Pod 地址池 → `jump outgoing` |

- Pod 侧的 `incoming` / `outgoing` 直接执行所在 Kubernetes Namespace 的策略，无需 verdict map。它们使用自己 netns 内的 set 副本，且只包含本节点 Pod 的成员，因为这里只检查同节点直连。
- 表族虽为 `inet`，但策略仅支持 IPv4：CNI 会在纳管接口上关闭 IPv6，Pod 基础链也显式丢弃该接口上的 IPv6 流量（不影响 `lo` 环回接口）。

### 策略下发与首包隔离流程

为了确保新建 Pod 在发出第一个数据包前就已受到策略保护，XNet 通过本地登记目录完成 `xnetd` 与 CNI `ADD` 的同步握手：

```text
Kubernetes API (Pod / Namespace / NetworkPolicy)
   │  List / Watch
   ▼
xnetd 控制器与规则编译
   ├─ (1) 更新有变化的 Pod 表 ──► 各 Pod netns (inet xnet_policy)
   ├─ (2) 更新宿主机表 ─────────► 宿主机 netns (inet xnet_policy)
   └─ (3) 写入本次 .ready 确认 ─► /run/xnet/subnet.json.policy/
                                         ▲
CNI ADD ── 写入 .json 端点登记 ───────────┘ (阻塞等待 .ready 确认后才放行 Pod)
```

1. **策略编译与成员更新**（[`informer.go`](../internal/policy/informer.go) · [`rules.go`](../internal/policy/rules.go) · [`membership.go`](../internal/policy/membership.go)）：client-go informer 监听 Pod、Namespace、NetworkPolicy 的增删改。同一个对象的待处理事件合并，单个 worker 更新受影响的状态并下发 nftables，不在每次事件后重新列出所有对象。Pod 变化只重算相关 IP 的 set 成员；Namespace 标签变化只重算该 Namespace 内 Pod 对 `namespaceSelector` 的匹配；NetworkPolicy 变化只重新编译它所在 Namespace 的策略。只有本地端点的资格或策略分派目标发生变化时，才更新相应的宿主机 verdict map 条目。命名端口用 `IP . 协议 . 端口` 三元组保存。CNI 端点登记仍每秒轮询，下发失败会重试。
2. **链内匹配逻辑**（[`render.go`](../internal/policy/render.go)）：
   - **未被该方向策略选中**：IP 不在隔离 set，直接 `return`（默认放行）。
   - **已被选中**：先放行 `ct direction reply ct state { established, related }` 回包 → 依次匹配允许规则（命中即 `return`）→ 末尾兜底 `counter drop`。
   - 注意：规则中的 `return` 只是退出 XNet 的策略链，**不是无条件放行整个包**——例如本地 Service 的 Egress 返回后仍会继续检查 Ingress，其他组件的防火墙规则也会照常执行。
3. **端点登记与清理**：默认目录为 `/run/xnet/subnet.json.policy/`（权限 `0700`；若配置了 `-subnet-file`，路径为 `<subnet-file>.policy`）。例如 `demo` Namespace 中的 `web` Pod 会生成两个控制文件（**都不是防火墙规则**）：
   - `demo_web_<id>.json`：CNI 写入的端点登记，包含 Pod UID、IP、网卡名、netns 路径及设备号/inode。
   - `demo_web_<id>.ready`：`xnetd` 写回的本次接入就绪确认。
   - `<id>` 是 CNI Container ID 的 SHA-256 前 32 个十六进制字符，用于区分同名 Pod 的不同 sandbox；过长的 Pod 名会截断。`DEL` 用 ADD 时缓存的文件名撤下登记，再归还 IP；也能清理旧版仅用完整哈希命名的文件。
4. **增量下发**（[`nft.go`](../internal/policy/nft.go)）：每张表单独提交一个 nftables 事务。标签变化只修改 set / map 元素；策略规则变化只更新涉及的链、set 和 map，未修改的链保留规则句柄与计数。**不同 Pod netns、宿主机及节点之间不是同一个事务**。
5. **漂移修复**：增量下发前以及每 30 秒巡检时，读回宿主机和 Pod 表并比对指纹（不含包数和字节数）。表被删除、修改或上次下发结果不确定时，会原子重建相关表，重置该表的计数器。无变更的巡检不重新读 Kubernetes 缓存或编译策略。这是事后修复，不能防止外部工具删表后、修复前的隔离空窗。

---

## 从 YAML 到 nftables：三个递进示例

以下三个例子在同一套最小环境上逐步叠加，均位于 Namespace `demo`，由 XNet 接入且网卡名为 `eth0`：

| Pod | 标签 | 所在节点 | Pod IP |
| --- | --- | --- | --- |
| `client` | `role: client` | Node A | `10.244.1.11` |
| `web-a` | `role: web` | Node A | `10.244.1.12` |
| `web-b` | `role: web` | Node B | `10.244.2.8` |

- 两个 Web 容器均声明了名为 `http` 的 TCP `8080` 端口。
- Node A 地址池为 `10.244.1.2-10.244.1.254`，Node B 为 `10.244.2.2-10.244.2.254`；假设节点上没有其他受管 Pod。

> [!NOTE]
> 下文 nftables 片段均为**不同 netns 中的规则摘录**。`incoming_demo` / `outgoing_demo` 中的 `demo` 是实际 Namespace；选择器 set 名末尾的 `HASH` 是稳定哈希的占位符。片段省略了无关规则，不可直接手工加载。

### 例 1：默认拒绝（Default Deny）

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: default-deny
  namespace: demo
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
```

`podSelector: {}` 选中 `demo` 下所有 Pod，Ingress 和 Egress 均被隔离且没有任何允许规则。以 `client` 的 **Pod netns** 为例：

```nft
table inet xnet_policy {
    set isolated_egress_demo {
        type ipv4_addr
        elements = { 10.244.1.11, 10.244.1.12 }
    }
    chain pod_out {
        type filter hook output priority filter; policy accept;
        oifname "eth0" ip daddr 10.244.1.2-10.244.1.254 jump outgoing
    }
    chain outgoing {
        ip saddr != @isolated_egress_demo return
        ct direction reply ct state { established, related } return
        counter drop
    }
}
```

- **同节点访问 `web-a`（`10.244.1.12:8080`）**：首包 TCP SYN 不是 `reply`，直接在 `client` Pod netns 的 `outgoing` 命中 `counter drop`，根本不会到达 `web-a`。
- **跨节点访问 `web-b`（`10.244.2.8:8080`）**：目的 IP 不在 Node A 地址池，`client` 的 `pod_out` 不拦截；数据包进入 **Node A 宿主机**后，经 `host_out → outgoing → outgoing_demo → counter drop` 被丢弃。

> 注意：两条路径的丢包计数分别出现在 **Pod netns** 和 **宿主机 netns** 中，排查时别看错了位置。

### 例 2：按标签与命名端口放行（Pod 直连 & ClusterIP）

在默认拒绝的基础上，需要成对放行：`client-to-web` 允许客户端访问同一命名空间中 Web Pod 的 TCP 命名端口 `http`；`web-from-client` 允许 Web Pod 接收同一命名空间中客户端发往 TCP 8080 的流量。

[`networkpolicy.yaml`](../examples/k8s/networkpolicy.yaml) 可一次应用这对策略。和例 1 不同，文件只对 `demo` 中带 `role: client` 或 `role: web` 标签的 Pod 默认拒绝入站与出站，并额外放行这两类 Pod 到集群 DNS 的 UDP/TCP 53。DNS 规则假设后端是由 XNet 接入、位于 `kube-system` 且带 `k8s-app: kube-dns` 标签的 Pod；如果集群的 DNS 部署不同，先核对实际后端。

先在测试集群上[启用策略](#部署到测试集群)，并准备专用的 `demo` 命名空间和上文所述的 Pod（Web 容器须声明名为 `http` 的 TCP 8080 端口）。示例文件不会创建命名空间或工作负载。

```bash
kubectl --context=xnet-test apply -f examples/k8s/networkpolicy.yaml
```

测试结束后，可用 `kubectl --context=xnet-test delete -f examples/k8s/networkpolicy.yaml` 删除这四条策略。

XNet 将两个 Web Pod 的地址与 `http` 解析出的端口写入同一个三元组 set。以下是 **Node A 宿主机表**摘录；Pod netns 中的策略链同样引用 named set，但只包含本节点成员。

```nft
table inet xnet_policy {
    set peer_port_demo_role_web_tcp_http_HASH {
        type ipv4_addr . inet_proto . inet_service
        elements = { 10.244.1.12 . tcp . 8080, 10.244.2.8 . tcp . 8080 }
    }
    map egress_by_pod_ip {
        type ipv4_addr : verdict
        elements = { 10.244.1.11 : goto outgoing_demo, 10.244.1.12 : goto outgoing_demo }
    }
    map ingress_by_pod_ip {
        type ipv4_addr : verdict
        elements = { 10.244.1.11 : goto incoming_demo, 10.244.1.12 : goto incoming_demo }
    }
    chain host_out {
        type filter hook output priority filter; policy accept;
        ip saddr 10.244.1.2-10.244.1.254 fib daddr type != local jump outgoing
        ip saddr 10.244.1.2-10.244.1.254 ip daddr 10.244.1.2-10.244.1.254 jump incoming
    }
    chain outgoing {
        ip saddr vmap @egress_by_pod_ip
        counter drop
    }
    chain outgoing_demo {
        ip saddr != @isolated_egress_demo return
        ct direction reply ct state { established, related } return
        ip saddr @target_demo_role_client_HASH meta l4proto tcp ip daddr . meta l4proto . th dport @peer_port_demo_role_web_tcp_http_HASH return
        counter drop
    }
    chain incoming {
        ip daddr vmap @ingress_by_pod_ip
        counter drop
    }
    chain incoming_demo {
        ip daddr != @isolated_ingress_demo return
        ct direction reply ct state { established, related } return
        ip daddr @target_demo_role_web_HASH ip saddr @peer_demo_role_client_HASH tcp dport 8080 return
        counter drop
    }
}
```

#### 同一个 HTTP 请求在四种目标下的执行路径

| 客户端请求目标 | 实际执行链路 |
| --- | --- |
| `10.244.1.12:8080`<br>（同节点 Pod IP） | **`client` Pod netns**：`output → pod_out → outgoing` 匹配放行 → IPvLAN 直投 → **`web-a` Pod netns**：`input → pod_in → incoming` 匹配放行。Node A 宿主机表不参与。 |
| `10.244.2.8:8080`<br>（跨节点 Pod IP） | **Node A 宿主机**：`output → host_out → outgoing → outgoing_demo` 放行 Egress → 经网络到达 **Node B 宿主机**：`input → host_in → incoming → incoming_demo` 放行 Ingress。 |
| `10.96.0.169:8090`<br>（ClusterIP → `web-a`） | 全程在 **Node A 宿主机**完成：`kube-proxy` 在 `output`（优先级 `-100`）DNAT 为 `10.244.1.12:8080` → `filter`（优先级 `0`）执行 `host_out → outgoing → outgoing_demo`（放行 Egress）后回到 `host_out` 继续执行 `incoming → incoming_demo`（放行 Ingress）→ 最后在 `postrouting` 做回流 SNAT。 |
| `10.96.0.57:8090`<br>（ClusterIP → `web-b`） | **Node A 宿主机** DNAT 为 `10.244.2.8:8080` → `host_out → outgoing → outgoing_demo` 放行 Egress（目的不在 Node A 地址池，不触发本地 `incoming`）→ **Node B 宿主机** `host_in → incoming → incoming_demo` 放行 Ingress。 |

**为什么 `host_out` 用 `jump` 而分派链用 `goto`？** 以本地 ClusterIP 为例，数据包流转如下：

```text
host_out:
  1. jump outgoing ──► outgoing: vmap 用源 IP 查到 goto outgoing_demo
                         └──► outgoing_demo: 匹配规则后 return（直接返回 host_out，不会落入 outgoing 末尾的 drop）
  2. jump incoming ──► incoming: vmap 用目的 IP 查到 goto incoming_demo
                         └──► incoming_demo: 继续检查目标 Pod 的 Ingress
```

正因如此，只配置 Egress 或 Ingress 其中一端时，连接仍会被另一端的默认拒绝阻断。

### 例 3：按外部 CIDR、排除段与端口范围放行

继续在 `client` 上叠加一条访问外部网段的 Egress 规则（`198.51.100.0/24` 仅作文档示例，不用于真实连通性测试）：

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: client-to-external
  namespace: demo
spec:
  podSelector:
    matchLabels: {role: client}
  policyTypes: [Egress]
  egress:
    - to:
        - ipBlock:
            cidr: 198.51.100.0/24
            except: [198.51.100.128/25]
      ports:
        - {protocol: TCP, port: 8443, endPort: 8445}
```

外部地址不在本节点 Pod 地址池内，走 **Node A 宿主机** `output → host_out → outgoing → outgoing_demo`。`outgoing_demo` 在兜底 `counter drop` 前新增一行：

```nft
ip saddr @target_demo_role_client_HASH ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return
```

- `198.51.100.7:8444`（TCP）：**放行**（若配置了出口 SNAT，源地址改写发生在之后的 `POSTROUTING`）。
- `198.51.100.130:8444`：命中 `except` 排除段，继续走到 `counter drop`。
- `198.51.100.7:8446`：超出端口范围 `8443-8445`，继续走到 `counter drop`。

---

## 启用条件与安全要求

### 集群与节点前提

> [!CAUTION]
> **禁止对存量 Pod 直接滚动开启！**
> 所有 XNet 节点必须保持同一模式。未重新走过 CNI `ADD` 的存量 Pod **没有 Pod 侧规则**，同节点直投将不受隔离。启用前请先暂停调度、停止或迁出所有旧 XNet Pod，确认已完成 CNI `DEL`，再启用策略模式并重建 Pod。

- **内核与组件**：节点需支持 IPvLAN L3S、conntrack 和 nftables。
- **容器运行时（CRI）**：
  - 需向 CNI 传递 `K8S_POD_NAMESPACE`、`K8S_POD_NAME`、`K8S_POD_UID`。
  - 默认假定 CRI 将 Pod netns 挂载在 `/run/netns`（通常与 `/var/run/netns` 相同）。若运行时使用其他目录，必须将该目录以**相同路径、只读、`HostToContainer` 挂载传播**的方式挂入 `xnetd`，否则新 Pod 的 CNI `ADD` 会失败。

### Agent 权限模型

与普通 IPvLAN L3S 模式相比，启用策略后 `xnetd` 新增的权限边界如下：

| 权限维度 | 策略模式配置 | 说明 |
| --- | --- | --- |
| **Linux Capabilities** | `NET_ADMIN` + **`SYS_ADMIN`** | 新增 `SYS_ADMIN` 用于 `setns` 进入 Pod netns；**不启用** `privileged: true`。该权限较大，仅授予受信任的节点 Agent。 |
| **Seccomp / LSM** | 必须允许 `setns` | `xnetd` 启动时会主动校验，**不会**自动降级为 `Unconfined`。 |
| **Kubernetes RBAC** | Pod、Namespace、NetworkPolicy 集群级 `list/watch` | 严格只读，无任何写权限。 |

### 业务 Pod 安全约束

如果业务容器拥有网络管理或原始套接字能力，就可以绕过 Pod IP 层规则甚至直接篡改自身的 nftables 表。因此策略模式强制要求：

1. **容器级校验（CNI `ADD` 阶段强拦）**：所有普通容器、init 容器和临时容器必须满足：
   - 显式声明 `capabilities.drop: [ALL]`；
   - 最多只能额外添加 `NET_BIND_SERVICE`（**严禁** `NET_RAW`、`NET_ADMIN`）；
   - 不得为特权容器（`privileged: true`）。
   - 不满足条件的 Pod 无法通过初始 CNI `ADD`。
2. **命名空间级准入**：业务命名空间必须启用 Pod Security Admission `restricted`（或等效准入策略），禁止 `hostPath`、宿主机命名空间以及事后注入不安全的临时容器。不要对不可信工作负载开放准入豁免。

---

## 部署与运行行为

### 部署到测试集群

基于当前版本构建并推送镜像（旧版 `v0.1.0` 镜像不支持 NetworkPolicy）。任选一种安装方式。

#### Helm

Chart 默认使用 `mode: ipvlan-l3s` 且开启策略。满足上述条件后，参照 [Helm 部署指南](development.md#使用-helm-部署到测试集群) 配置镜像和父接口即可安装。如需关闭，设置 `networkPolicy.enabled: false`，已有策略部署须先按[安全停用步骤](#安全停用步骤)清理。

Chart 的策略挂载与 Kustomize 一致，使用 `/run/netns`；若 CRI 使用不同路径，部署前须按[启用条件](#启用条件与安全要求)调整挂载。

#### Kustomize

1. 按测试环境修改基础清单 [`examples/k8s/xnet-ipvlan-l3s.yaml`](../examples/k8s/xnet-ipvlan-l3s.yaml) 中的镜像地址和父接口名称。
2. 使用 Kustomize 策略覆盖清单渲染并部署（`--load-restrictor=LoadRestrictionsNone` 仅用于引用仓库内上一级目录的基础清单）：

```bash
K8S_CONTEXT=xnet-test
kubectl kustomize examples/k8s/l3s-network-policy --load-restrictor=LoadRestrictionsNone > /tmp/xnet-l3s-policy.yaml
kubectl --context="$K8S_CONTEXT" apply -f /tmp/xnet-l3s-policy.yaml
kubectl --context="$K8S_CONTEXT" -n kube-system rollout status daemonset/kube-xnet-ds
```

### 运行时与异常场景行为

| 场景 | XNet 行为 |
| --- | --- |
| **Agent 启动** | 先完成 API 缓存同步并下发宿主机规则，**之后**才发布 CNI 配置，避免节点未就绪时放行流量。 |
| **CNI `ADD` 校验或下发失败** | 缺少权限、Pod 身份不匹配或规则下发失败时，CNI `ADD` 直接失败，**绝不放行新 Pod**。 |
| **Kubernetes API 断连** | 已有 Pod 继续沿用最后一次成功下发的规则；新策略需待控制面恢复后自动收敛。 |
| **Agent 退出或重启** | 保留现有策略表，避免重启窗口期撤掉过滤。**切勿同时运行会清空整个 nftables ruleset 的防火墙管理工具。** |

从旧对象名升级时，Agent 会在各 netns 中原子重建策略表，规则计数器会重置。引用旧 map 或 set 名的排障脚本需更新。
端点登记文件不需要迁移；若要回滚到不识别可读文件名的 CNI 版本，请先用当前 CNI 完成新格式 Pod 的 `DEL`，再替换 CNI 二进制。

---

## 规则查看与排障

排障时的核心原则：**跨节点 / 外网 / Service 看宿主机表，同节点 Pod 直投看 Pod 侧表**。

### 第 1 步：获取目标 Pod 的节点、IP 与 UID

```bash
K8S_CONTEXT=xnet-test  # 替换为你的测试集群 context
NS=default
POD=example

kubectl --context="$K8S_CONTEXT" -n "$NS" get pod "$POD" \
  -o jsonpath='{.spec.nodeName}{"\t"}{.status.podIP}{"\t"}{.metadata.uid}{"\n"}'
```

### 第 2 步：查看宿主机侧规则（跨节点 / 外网 / Service）

登录第 1 步查到的节点执行以下只读命令（若只能通过 `kubectl` 操作，也可 `kubectl exec` 到同节点的 `kube-xnet-ds` Pod 内运行 `nft`——该 Pod 使用 `hostNetwork`，看到的同样是宿主机表）：

```bash
# 查看整张宿主机表
sudo nft -a list table inet xnet_policy

# 按 Pod IP 查分派结果，再查看 goto 对应的链及其引用的 set
sudo nft list map inet xnet_policy egress_by_pod_ip
sudo nft list map inet xnet_policy ingress_by_pod_ip
```

- 排查跨节点流量时，**源节点看 `egress_by_pod_ip`**、**目标节点看 `ingress_by_pod_ip`**。IP 对应 `goto` 就继续查对应链和 set；对应 `return` 表示此 Namespace 没有该方向的策略。若 IP 未出现在 map 中，则会命中分派链的兜底 `counter drop`。

### 第 3 步：查看 Pod 侧规则（同节点直投）

在 Pod 存活期间，在同一节点上通过 `POD_UID` 从端点登记目录找到其 `NetNS`，再用 `nsenter` 进入查看：

```bash
POD_UID='<第 1 步查到的 Pod UID>'
NETNS=$(sudo find /run/xnet/subnet.json.policy -maxdepth 1 -type f -name '*.json' \
  -exec jq -r --arg uid "$POD_UID" 'select(.UID == $uid) | .NetNS' {} +)

if [ -n "$NETNS" ] && [ -e "$NETNS" ]; then
  sudo nsenter --net="$NETNS" -- nft -a list table inet xnet_policy
else
  printf '未找到有效的 Pod netns，请核对节点、Pod UID 和 CNI 端点登记。\n' >&2
fi
```

> [!TIP]
> **常见排障提醒**
> - **不要**为了排障给业务容器加防火墙权限。
> - `kubectl get networkpolicies` 只能说明 API 对象存在；宿主机表存在也不代表 Pod 侧表已装好。
> - 若新 Pod 卡在 CNI `ADD`：优先检查目标节点的 `xnetd` 日志、`/run/xnet/subnet.json.policy/` 中的端点登记文件，以及 CRI 的 netns 目录是否已正确挂载给 `xnetd`。

---

## 已支持的语义与已知限制

### 已支持

- `networking.k8s.io/v1` 的 `Ingress` / `Egress`、按方向隔离、默认拒绝、多条策略并集与 conntrack 回包放行。
- 未被策略选中的 Pod 默认不隔离；Pod 访问自身所在宿主机不受策略限制。
- `podSelector`、`namespaceSelector`、IPv4 `ipBlock` 与 `except`。
- `TCP` / `UDP` / `SCTP` 协议、数字端口、命名端口以及 `endPort` 端口范围。

### 暂不支持 / 尚未验收

- **不支持**：`hostNetwork` Pod、额外挂载的 CNI 网卡、IPv6。
- **尚未验收**：`NodePort`、`HostPort`、非 Pod 的 Service 后端，以及大规模策略下的性能与收敛表现。
- **生效一致性**：仅保证单个 netns 内的一次 nftables 事务原子提交，不保证跨 Pod netns 或跨节点同时生效。

---

## 验证与停用

### 本地双节点冒烟测试

无需完整集群，可在测试机上运行双节点隔离冒烟测试（使用真实双节点 IPvLAN L3S + nftables，配合模拟 API Watch 和 Service DNAT，覆盖首包隔离、策略动态增删、回包放行、不安全 Pod 的 `ADD` 回滚，Pod / Namespace 标签变化只增删 set 元素、策略修改保留无关链，以及无 API 事件时修复宿主机和 Pod 的规则漂移）：

```bash
make build
sudo ./script/test/ipvlan-l3-smoke.sh l3s --network-policy

# 若标准 CNI 插件不在 /opt/cni/bin：
# sudo env CNI_PATH=/path/to/plugins ./script/test/ipvlan-l3-smoke.sh l3s --network-policy
```

### 真实集群验证记录（verdict map / named set 重构前）

- **测试环境**：Kubernetes `v1.35.10`，3 个 Debian 12 / Linux 6.1 节点，`containerd 2.4.2`，`kube-proxy` iptables 模式。
- **覆盖路径**：同节点 Pod IP、跨节点 Pod IP、ClusterIP → 本地后端、ClusterIP → 远端后端（共 4 条 TCP 路径）。
- **验证项**：
  - 4 条路径均验证了默认拒绝、单端放行仍阻断、两端放行恢复连通、删除策略后恢复默认放行；
  - 默认拒绝策略下，新建 Pod 的首个连接被成功阻断（首包隔离）；
  - 删除测试命名空间后，三台节点均无残留端点登记文件。

### 安全停用步骤

> [!CAUTION]
> 清理节点规则时**切勿执行 `nft flush ruleset`**，以免误删 `kube-proxy` 或宿主机其他组件的防火墙规则！

1. **排空工作负载**：先停止或迁出所有依赖 XNet 的 Pod，等待 CNI `DEL` 执行完成。
2. **卸载策略部署**：若使用 Helm，按[部署指南](development.md#使用-helm-部署到测试集群)执行 `helm uninstall`；若使用 Kustomize，使用安装时渲染的清单执行删除。
3. **清理各节点自有表**：确认没有依赖该防护的存量 Pod 后，在**每台测试节点**仅删除 XNet 自有表（若存在）：
   ```bash
   sudo nft delete table inet xnet_policy
   ```
4. **恢复普通部署**：重新部署不带策略的 XNet 清单，再重建业务 Pod。
