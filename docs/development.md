# XNet 开发与测试指南

> [!WARNING]
> 本地构建与静态检查**无需 root**。所有涉及真实网卡、路由、`iptables` / `nftables` 的网络测试与集群部署，请**仅在可回滚的 Linux 测试虚拟机或测试集群**中执行，切勿在生产节点试跑。

## 目录

- [1. 环境准备](#1-环境准备)
- [2. 本地构建与提交前检查](#2-本地构建与提交前检查)
- [3. 构建、推送与集群部署](#3-构建推送与集群部署)
  - [启动参数与子网配置](#启动参数与子网配置)
  - [旧版本迁移](#旧版本迁移)
- [4. 测试脚本指南](#4-测试脚本指南)
  - [单机 xnetd 测试脚本](#单机-xnetd-测试脚本)
  - [双节点 IPvLAN L3S 测试脚本](#双节点-ipvlan-l3s-测试脚本)
  - [单机 CNI 测试脚本](#单机-cni-测试脚本)
- [5. 推荐开发顺序与代码约定](#5-推荐开发顺序与代码约定)
- [6. 手工验收清单与测试矩阵](#6-手工验收清单与测试矩阵)
- [7. 排障与日志](#7-排障与日志)

---

## 1. 环境准备

建议在 Linux 主机或 Linux 虚拟机中进行开发与网络实验，并准备以下环境：

- **基础构建工具**：Go 工具链（版本以 [`go.mod`](../go.mod) 为准）、`make`、`jq`（脚本与配置校验需要）。
- **网络实验权限**：隔离 netns 测试需要 `root`、`CAP_NET_ADMIN`、`CAP_NET_RAW`、`CAP_SYS_ADMIN` 及可用的 setns。
- **网络与 CNI 工具**：`iproute2`（`ip`、`tc`）、`iptables`、网络命名空间工具，以及标准 CNI 插件（`ipvlan`、`host-local`、`portmap`）；策略测试另需 `nftables`。
- **测试网络资源**：至少一个可用于实验的父接口和独立测试网段；多节点实验还需要可控的二层/三层底层网络。

> [!TIP]
> 实验前确认测试机支持快照回滚或重启恢复；每次网络实验建议记录**内核版本、父网卡名、网段、MTU 与容器运行时版本**，便于复现和对比。

---

## 2. 本地构建与提交前检查

### 常用开发命令（无需 root）

```bash
make build           # 编译生成 bin/xnet 和 bin/xnetd
make smoke           # 构建并执行 CNI VERSION 冒烟检查
make test            # 运行 Go 单元测试
make check-scripts   # 仅检查 Shell 和 JSON 配置语法（需要 jq）
```

### 每次提交前必跑

```bash
make fmt             # 格式化 Go 源码
make check           # 运行格式检查、脚本/JSON 语法检查、单元测试、go vet 与 CNI VERSION 冒烟
make check-helm      # Helm 与 YAML/Kustomize 一致性检查
go test -race ./...  # 并发访问检测
git diff --check     # 检查行尾空白与冲突标记
```

> [!NOTE]
> `make check` 不会修改源码，也不会执行需要 root 的特权网络测试脚本，可放心在日常开发机上运行（依赖 `jq`）。修改 Helm Chart 或部署清单后，另运行 `make check-helm`（需 Helm 和 `kubectl`，不连接集群）。

---

## 3. 构建、推送与集群部署

### 使用 Helm 部署到测试集群

安装 Helm 3 或更新版本，并先[构建和推送镜像](#镜像与参数说明)。[Chart](../charts/xnet/) 沿用 YAML 部署的前置条件、资源名和宿主机路径。同一集群只运行一个 XNet release，不可与 YAML 部署或其他 CNI 混用。

默认安装 IPvLAN L3S 并开启实验性 NetworkPolicy。请使用当前源码构建的镜像，并确认满足[策略启用条件](network-policy.md#启用条件与安全要求)。在仓库根目录创建 `xnet-values.yaml`，填入实际镜像和父接口：

```yaml
image: registry.example.com/xnet:dev-123  # 必填，使用所有节点都能拉取的镜像
masterInterface: eth0
networkPolicy:
  enabled: true
```

不需要策略时设为 `networkPolicy.enabled: false`。Chart 0.2.0 移除了 `mode`，旧 values 中包含该字段时 schema 校验会失败。

```bash
K8S_CONTEXT=xnet-test
helm template xnet ./charts/xnet -n kube-system -f xnet-values.yaml
helm upgrade --install xnet ./charts/xnet --kube-context "$K8S_CONTEXT" -n kube-system -f xnet-values.yaml
kubectl --context="$K8S_CONTEXT" -n kube-system rollout status daemonset/kube-xnet-ds --timeout=2m
```

升级当前版本 release 时，在 values 文件中显式保留 `networkPolicy.enabled`，以免 Chart 默认值改变现有部署。仅升级镜像时更新标签，再用同一文件执行升级。旧版本必须遵循[迁移流程](#旧版本迁移)。请勿在存量 Pod 上直接滚动启停 NetworkPolicy；应先停止或迁出依赖 XNet 的 Pod、确认 CNI `DEL` 完成，再卸载旧部署、检查宿主机残留后重新安装。从 YAML 切换到 Helm 时也遵循这个流程，不要直接接管资源。实验性策略的启用条件和额外清理步骤见 [NetworkPolicy 指南](network-policy.md)。

卸载时先完成上述工作负载清理，再运行：

```bash
helm uninstall xnet --kube-context "$K8S_CONTEXT" -n kube-system --cascade=foreground --wait
```

### 一键构建、推送并部署到测试集群

以下为 YAML 安装方式，需要本机已安装 Docker 和 `kubectl`（无需提前在宿主机执行 `make build`）。请先确认基础清单 `examples/k8s/xnet.yaml` 中的 `-master-interface` 与测试节点实际父网卡一致，然后在仓库根目录执行：

```bash
make k8s-deploy K8S_CONTEXT=xnet-test
```

普通 YAML 默认不启用 NetworkPolicy。若需手工应用已准备好镜像的清单：

```bash
kubectl --context=xnet-test apply -f examples/k8s/xnet.yaml
# 或在满足策略启用条件时（任选一种部署方式）：
kubectl --context=xnet-test apply -k examples/k8s/network-policy/
```

`xnet.yaml` 指向 `base/xnet.yaml`，Kustomize 同样复用该基础清单，无需放宽加载限制。策略部署的额外资源和安全停用步骤见 [NetworkPolicy 指南](network-policy.md)。

### 启动参数与子网配置

`xnetd` 只使用 IPvLAN L3S。未指定 `-master-interface` 时自动发现默认 IPv4 路由的接口。

| 参数 | 用途 |
| --- | --- |
| `-kubeconfig-file` | Kubernetes 配置文件 |
| `-subnet-file` | 子网发布路径（默认 `/run/xnet/subnet.json`） |
| `-pod-cidr` | 集群 PodCIDR（指定时使用 Standalone） |
| `-node-cidr` | 本节点 PodCIDR（Standalone 必填） |
| `-service-cidr` | 集群 ServiceCIDR（Standalone 必填） |
| `-master-interface` | IPvLAN 父接口 |
| `-network-policy` | 启用实验性 NetworkPolicy（默认 false，仅 Kubernetes 模式） |
| `-v` | 日志级别 |

```bash
# Kubernetes：从 kubeadm-config 与 Node 读取 CIDR
./bin/xnetd -master-interface=eth0 -network-policy=true

# Standalone：显式 CIDR，不启动 Informer，不启用 NetworkPolicy
./bin/xnetd -master-interface=eth0 -pod-cidr=172.24.0.0/16 \
  -node-cidr=172.24.1.0/24 -service-cidr=10.96.0.0/12
```

以上命令只应在专用测试环境中运行。Standalone 同样初始化本机路由与 NAT，但不自动配置远端节点路由。

新的 `subnet.json`：

```json
{
  "podCIDR": "172.24.0.0/16",
  "serviceCIDR": "10.96.0.0/12",
  "nodeCIDR": "172.24.1.0/24",
  "masterInterface": "eth0"
}
```

启用策略后额外发布 `"policyDir": "/run/xnet/subnet.json.policy"`（沿用 `<subnet-file>.policy`）。子网文件在数据面（及可选策略）就绪后原子替换发布；缺少 `masterInterface` 的旧配置会被拒绝。

### 从测试集群卸载

卸载 YAML 部署前，先停止或迁移依赖 XNet 的 Pod，并确认其完成 CNI `DEL`，否则旧 Pod 的网络可能无法正常清理。卸载后，在部署替代 CNI 前，节点无法为新 Pod 建立网络。

```bash
make k8s-uninstall K8S_CONTEXT=xnet-test
```

卸载会删除清单中的 Kubernetes 资源，等待 DaemonSet 的 Pod 终止；资源已不存在时可以重复执行。若使用了自定义部署清单，请通过 `K8S_MANIFEST` 指定同一份清单。`xnetd` 正常退出时会清理其写入的宿主机 CNI 文件和数据面；若节点离线或进程被强制终止，请检查残留，不要直接安装另一套 CNI。

### 镜像与参数说明

- **`K8S_CONTEXT` 必填**：`make k8s-deploy` 会校验该上下文是否存在，不会默认使用当前上下文，防止误操作到其他集群。它在内存中临时替换清单里的镜像地址，不会改写源码中的 YAML 文件。
- **镜像标签规则**：默认镜像为 `192.168.20.1/xnet:<Git 短提交号>`（**未提交改动不会改变标签**）。可通过 `IMAGE=<完整镜像名>` 覆盖；由于清单采用 `IfNotPresent` 拉取策略，**不要复用旧标签**，以免节点继续运行缓存的旧镜像。
- **仅构建与推送（不部署）**：执行 `make image && make push`（若覆盖 `IMAGE`，两次命令须传相同的值）。
- **架构与仓库连通性**：按测试节点 CPU 架构构建，确保所有节点均可拉取镜像；若使用纯 HTTP 私有仓库，需在构建机 Docker 和各节点容器运行时中显式允许访问该 HTTP 仓库。

### 发布版本镜像

在确认要发布的提交后，先创建 Git 标签，再执行：

```bash
git tag -a v1.0.1 -m "Release v1.0.1"  # 标签已存在则跳过
make release VERSION=v1.0.1
```

该目标只构建标签对应的源码，不包含工作区改动。它先推送 `192.168.20.1/xnet:v1.0.1`，再将同名 Git 标签推送到 `origin`，不会部署集群。可用 `IMAGE_REPO=registry.example.com/xnet` 指定其他镜像仓库（不带标签）。

`origin` 已有同名标签时会拒绝发版。请勿并发发布同一版本，也不要复用镜像版本标签。若镜像已推送但 Git 标签推送失败，修复后只需执行 `git push origin refs/tags/v1.0.1`。

### 集群前置条件与运行期行为

| 检查项 | 要求与说明 |
| --- | --- |
| **集群与 `kube-proxy`** | 基于 `kubeadm`（存在 `kube-system/kubeadm-config` 且 Node 已分配 `spec.podCIDR`）；`kube-proxy` 使用 `iptables` 模式；镜像内 `iptables` 后端必须与宿主机一致。 |
| **节点 CNI 插件** | 测试节点 `/opt/cni/bin` 已有标准 `ipvlan` 插件，以及 `host-local` 和 `portmap`。 |
| **内核能力** | IPvLAN L3S 需开启 `CONFIG_IPVLAN_L3S` 及对应 conntrack/NAT 支持。 |
| **Agent 节点监听行为** | 通过 `NODE_NAME`（未设置时回退主机名）识别本节点。监听全部 Node。Watch 断开自动重连；遇到不可恢复错误（如 L3S 路由冲突或不可达下一跳）则报错退出，由 DaemonSet 重启。 |
| **宿主机改动与 CIDR 变更** | Agent 会写入 CNI 二进制/配置并修改 IPv4 转发、网卡、iptables/路由，**切勿与现有 CNI 混用**。数据面就绪后才原子发布 `/run/xnet/subnet.json`。本节点 PodCIDR 在单次运行期间固定；若变更或丢失，Agent 会报错退出并清理数据面，不做在线重建。调整前应先排空节点（drain），否则退出清理可能中断现有 Pod 的网络。 |
| **出口 SNAT 边界** | 仅为经 CNI 父接口出站的本节点 Pod 外部流量做 `MASQUERADE`（排除 Pod 网段和原始目的为 Service 网段的流量）；若实际默认出口不是 CNI 父接口，需另配出口 SNAT 或回程路由。 |
| **已知未完善行为** | 当前 `CHECK` 不校验网络状态；L3S 默认路由配置失败会回滚委托 `ADD`（`DEL` 失败保留缓存供重试）。真实集群中的故障回滚、重启恢复、Pod/Service/NodePort/HostPort 连通性仍待验收。 |

> 地址规划、流量路径与规则展开请参阅 [IPvLAN L3S 数据面](datapath.md)。

### 旧版本迁移

本次为破坏性变更：不支持 macvlan bridge、IPvLAN L2 或普通 IPvLAN L3，也不支持带旧参数或旧子网格式的 L3S 部署直接滚动升级。删除了 `-stick-cni-type`、`-stick-cni-mode`、`-ipvlan-neigh-mac`，`-stick-cni-master` 更名为 `-master-interface`。旧 `Master` 对象与 `DefaultNeighMac` 被移除，Helm `mode` 已删除。

1. 保存旧版代码、镜像、部署清单和配置。
2. 暂停旧模式 Pod 调度及创建，迁出或停止所有旧 XNet 管理的 Pod。
3. 等待旧版 CNI DEL 完成（保留旧 CNI 二进制及委托插件直到清理结束）。
4. 使用旧版卸载流程清理宿主机数据面及 CNI 文件；启用过策略时遵循 [安全停用步骤](network-policy.md#安全停用步骤)。
5. 在每个节点确认以下旧资源已清理，若仍有不明归属的资源，停止自动删除并报告冲突：
   - `ip -d link show xnet`：旧设备；同名非 L3S 设备不会被新 Agent 删除。
   - `tc qdisc show dev "$PARENT"` 与 `tc filter show dev "$PARENT" egress`（以及 ingress）：旧 XNet 的 Qdisc、Filter 由旧版负责清理。
   - `iptables -t nat -S`：XNet 自有 NAT 链（包括旧 `XNET-PREROUTING`）；不要修改其他组件的链。
   - `ip -4 route show proto 200`：XNet 自有 Host-GW 路由。
   - `/run/xnet/subnet.json`、遗留 CNI 配置和二进制、`/var/lib/cni/xnet/` 委托缓存、对应网络的 host-local 分配记录（`/var/lib/cni/networks/<网络名>/`）、`<subnet-file>.policy` Endpoint 记录和 XNet nftables 表。
6. 用新镜像、新启动参数和新配置部署 XNet，重新创建 Pod。
7. 验证基础连通性、Service 和 NetworkPolicy，再恢复调度。

**不要直接清空整个 `/var/lib/cni/`、整个 iptables/nftables ruleset 或父接口的全部 TC Qdisc/Filter。** 仅在确认旧 Pod 已退出、IP 不再使用且资源明确属于 XNet 时，才能清理对应残留。新版本仅保留按旧缓存插件类型处理 DEL 以及精确清理 XNet 自有旧 PREROUTING 链的能力，不负责清理旧模式设备和 TC 规则。

---

## 4. 测试脚本指南

### 单机 xnetd 测试脚本

在可回滚的 **Linux 测试虚拟机**中，安装 `iproute2`（`ip`、`tc`）、`iptables`、`jq` 后运行：

```bash
make test-xnetd
# 若二进制已编译，也可直接执行：
sudo ./script/test/xnetd-smoke.sh
```

- **权限处理**：`make test-xnetd` 会先以普通用户编译二进制，仅在运行脚本时调用 `sudo`。
- **测试内容**：在独立网络命名空间中利用临时 `veth`、显式 IPv4 CIDR 和模拟旧 XNet NAT 链，验证 **IPvLAN L3S** 重复启停、父接口自动发现及旧链清理，核对 `subnet.json`、`xnet` 接口、两条 SNAT 规则、无 TC 重定向、非法配置/同名设备保护，以及 `SIGTERM` 后的退出清理，失败时打印 Agent 日志。
- **测试边界**：无需 Kubernetes 或标准 CNI 插件，不修改宿主机 CNI 目录；**不验证**真实 Pod/Service 连通性或 Kubernetes Watch（`make check` 不包含此脚本）。

### 双节点 IPvLAN L3S 测试脚本

在可回滚的 Linux 测试虚拟机中，除上述工具外，还需准备 `ping`、`python3`，以及标准 `ipvlan`、`host-local` CNI 插件（默认路径 `/opt/cni/bin`）：

```bash
make test-netns

# 若标准 CNI 插件位于其他目录：
CNI_PATH=/path/to/plugins make test-netns
# 已编译时也可直接运行：sudo ./script/test/netns-smoke.sh
```

- **测试内容**：创建隔离的双节点、Pod 及外部网络命名空间，通过模拟 Node API 启动两个真实 `xnetd`，完整验证：
  - `host-gw` 路由协调与退出清理
  - `xnet` CNI `ADD` / `DEL`（含重复 DEL）、IPvLAN L3S、NodeCIDR 掩码、无网关直连默认路由、无 TC 和永久邻居项
  - 宿主机与 Pod 通信、同节点与跨节点 Pod 通信
  - L3S 出口 SNAT，以及同/跨节点模拟 ClusterIP DNAT（验证本地回流 SNAT）
  - 注入默认路由冲突，验证 `ADD` 失败回滚
- **测试边界**：使用独立的临时 IPAM 网络名，无需真实 Kubernetes；**不能替代**真实集群中 `kube-proxy`、容器运行时、NodePort、HostPort 及非 Pod Endpoint 的端到端验收。

#### nftables 策略挂点验证

另需安装 `nft`。以下命令在前述双节点测试中临时安装探针，只修改测试 netns 的 `ip xnet_policy_probe` 表：

```bash
make test-policy-hooks
# 或 sudo ./script/test/netns-smoke.sh --policy-hooks
```

探针用新建 TCP 连接验证每个挂点：装规则前可连接，装规则后超时且阻断计数增加，删规则后恢复。覆盖同/跨节点 Pod 直连，以及模拟 ClusterIP 到同/跨节点后端（同时改写地址和端口）。已在 Linux 6.1、nftables 1.0.6、iptables 的 `nf_tables` 后端上通过。这是数据路径验证。要连同控制器验证策略动态增删、首包隔离和 CNI 回滚，使用 [`make test-network-policy`](network-policy.md#验证与停用)。

### 单机 CNI 测试脚本

[`script/test/`](../script/test/) 提供了不启动 Agent 即可手工调试 `xnet` CNI 的工具脚本（**仅在可回滚的 Linux 测试机运行**）。

**准备步骤：**
1. 执行 `make build`。
2. 确保已安装 `jq`、`iproute2`，且 `/opt/cni/bin/` 下已有 `ipvlan` 和 `host-local`。
3. 按实际父接口和测试网段修改 [`script/test/subnet-example.json`](../script/test/subnet-example.json)。

**运行示例：**

```bash
# 在临时网络命名空间中验证 CNI ADD / DEL
sudo ./script/test/priv-net-run.sh ip addr

# 结合本机 Docker 验证（前台运行）
sudo ./script/test/docker-run.sh busybox ip addr
```

- **自定义路径**：默认仅加载 `basic-test.conf`，从仓库 `bin/` 和 `/opt/cni/bin/` 查找插件。可用 `CNI_PATH` 指定其他绝对路径，或用 `NETCONFPATH` 指定独立测试配置目录（脚本会读取该目录下所有 `.conf`，**切勿**指向集群的 `/etc/cni/net.d`）。
- **清理缓存**：`script/test/cleanup.sh` 仅清除 `test-xnet` 的委托缓存和 IPAM 分配记录。请**务必在测试容器与网络命名空间都已删除后**再执行，避免提前释放仍在使用的 IP。

---

## 5. 推荐开发顺序与代码约定

### 推荐开发顺序

1. **纯逻辑先行**：先实现配置解析、地址/路由计算等不依赖内核的代码，用表驱动单元测试覆盖边界条件。
2. **打牢 CNI 生命周期**：优先保证错误回滚、状态原子持久化与幂等 `DEL`。
3. **隔离 netns 单机验证**：在独立网络命名空间中验证单节点设备、路由与规则行为。
4. **多节点集群验收**：最后在多节点 Kubernetes 环境中验证 Agent、跨节点通信及策略。

> 尚未建立可重复的单节点验证前，不要同时引入覆盖网络和 NetworkPolicy。

### 代码与文档约定

- **先校验，后操作**：所有外部输入先完成校验，再执行内核或 Kubernetes API 调用。
- **上下文清晰的错误**：错误信息应包含操作动作与目标资源，但不泄漏敏感凭据或完整配置。
- **逆序回滚**：每创建一个资源都明确其清理责任；失败路径按创建逆序回滚。
- **明确资源所有权**：所有 Linux 网络资源（网卡、路由协议号、iptables 链、nftables 表）均须具备清晰标识，严禁误删其他组件的资源。
- **测试伴随代码**：新增非平凡逻辑至少配备一个单元测试或可重复的断言式验收脚本。
- **诚实记录文档**：文档中的“支持”必须有可复现的测试支撑；尚未落地的想法一律标明“规划”或“待验证”。

---

## 6. 手工验收清单与测试矩阵

### CNI 手工验收清单

使用隔离的临时 netns 和测试配置，逐项确认以下行为：

#### `ADD`
- [ ] 配置版本、网络名、插件类型及必需字段不合法时，返回清晰错误。
- [ ] 目标 netns 中正确创建预期接口，接口名、状态、MTU 与 IP 地址无误。
- [ ] 路由表使用无网关直连默认路由及 NodeCIDR 掩码。
- [ ] 标准输出为容器运行时可解析的合法 CNI JSON，未混入调试日志。
- [ ] `ADD` 中途失败后，已创建的接口、地址、路由与状态文件能够完整回滚。

#### `DEL`
- [ ] 正常删除后无残留接口、地址、路由或状态文件。
- [ ] 对同一容器重复执行 `DEL`，不会因资源已不存在而报致命错误。
- [ ] 目标 netns 已提前被删除时，宿主机侧残留状态与 IPAM 仍可安全清理。
- [ ] 清理逻辑基于 `ADD` 时持久化的状态信息，不依赖当前节点配置未发生变化。

#### `CHECK` 与重启
- [ ] 网络配置不匹配或状态损坏时，`CHECK` 能准确上报异常。
- [ ] CNI 插件升级或 Agent 重启后，已有 Pod 仍可正常执行 `DEL`。
- [ ] 并发或重复调用不会产生同名设备、重复 IP 或重复规则。

### 数据面验收矩阵

以下为真实集群 E2E 待验收清单（隔离 netns 结果不替代该验收）：

| 验收场景 | 状态 | 记录要点 |
| --- | --- | --- |
| **Pod → 同节点 Pod** | 待测 | 接口模式、IP/掩码、连通性 |
| **Pod → 跨节点 Pod** | 待测 | 远端 PodCIDR 路由及下一跳节点 IP |
| **Pod → 宿主机节点** | 待测 | 注意 IPvLAN 子接口与父接口的通信限制 |
| **Pod → Service (ClusterIP)** | 待测 | 路由、iptables / `kube-proxy` 及回流 SNAT 行为 |
| **Pod → 外部网络** | 待测 | 出口 SNAT 命中情况及上游回程路由要求 |
| **MTU 与路径边界** | 待测 | 底层网络 MTU、分片与 PMTU 行为 |
| **Agent / CNI 重启** | 待测 | 重启后的网络连通性恢复与资源清理情况 |

> [!NOTE]
> 验收记录至少应包含：**测试拓扑、执行命令、预期结果、实际结果、失败日志和清理步骤**。不要只写一句“Pod 状态为 Running”。

---

## 7. 排障与日志

### 推荐排查顺序（从下到上）

1. **检查 CNI 入口**：确认 `/etc/cni/net.d/` 配置文件、`/opt/cni/bin/` 二进制权限及运行时传入的环境变量。
2. **检查 Pod netns**：确认目标 netns 存在，且网卡创建在了正确的命名空间中。
3. **核对设备、路由与邻居**：在 Pod 与宿主机侧执行 `ip -d link`、`ip addr`、`ip route`、`ip neigh`。
4. **检查底层与父接口**：核对父接口状态、默认路由、MTU，以及底层交换网络是否放行所需二层/三层流量。
5. **检查 NAT 与策略**：核对 `iptables -t nat -S`、`iptables -t nat -L -v` 及（启用策略时）`nft list table inet xnet_policy` 的规则和命中计数。
6. **检查 Kubernetes 与 Agent 日志**：最后核查 Node `spec.podCIDR`、`kubeadm-config` 及 `xnetd` Pod 日志。

### 日志输出规范

- **`xnetd` 日志**：使用 `klog` 输出结构化日志至**标准错误（stderr）**。默认输出关键运行信息与错误；在 DaemonSet 的 `args` 中添加 `-v=2` 可查看 Kubernetes 客户端的配置来源及回退原因。
- **`xnet` CNI 日志**：所有诊断日志**只能写入标准错误（stderr）**；标准输出（stdout）严格保留给 CNI 协议 JSON 结果与标准错误结构。
