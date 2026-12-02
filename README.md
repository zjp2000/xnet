# XNet

XNet 是一个面向 Kubernetes 的实验性 CNI 网络插件，基于 Linux 原生的 **macvlan** 和 **ipvlan** 为 Pod 提供 IPv4 网络接入，无需隧道封装。

> [!WARNING]
> **当前处于实验阶段**，尚未完成真实 Kubernetes 集群的端到端验收。
> 部署 XNet 会修改宿主机的网卡、路由、IPv4 转发以及 `iptables` / `tc` 规则。请仅在**可回滚的测试环境**中使用，切勿与现有 CNI 混用。

## 目录

- [核心组件](#核心组件)
- [三种数据面模式对比](#三种数据面模式对比)
- [快速开始](#快速开始)
- [本地测试](#本地测试)
- [文档导航](#文档导航)
- [许可证](#许可证)

---

## 核心组件

XNet 由两个二进制组成，分别负责**节点网络准备**与 **Pod 网络接入**：

| 组件 | 源码目录 | 职责说明 |
| --- | --- | --- |
| **`xnetd`**（Node Agent） | [`cmd/xnetd/`](cmd/xnetd/) | 以 DaemonSet 运行在每个节点。从 Kubernetes（`kubeadm-config` 与 Node 对象）或命令行参数获取 CIDR，配置宿主机数据面（`xnet` 接口、路由、NAT / TC 规则），默认将节点子网配置发布到 `/run/xnet/subnet.json`。 |
| **`xnet`**（CNI 插件） | [`cmd/xnet/`](cmd/xnet/) | 由容器运行时调用。读取 `/run/xnet/subnet.json`，委托标准 `macvlan` / `ipvlan` 插件创建或清理 Pod 网卡，并由 `host-local` 分配 IP。已实现 `ADD` 和 `DEL`（`CHECK` 暂未校验实际网络状态）。 |

---

## 三种数据面模式对比

XNet 提供三种数据面模式，**同一集群只能选择其中一种部署**：

| 模式 | 适用场景与跨节点方式 | 核心机制 | 当前验证状态 | 部署清单 |
| --- | --- | --- | --- | --- |
| **[macvlan bridge](docs/macvlan-bridge.md)** | 节点处于**同一二层网络**，且底层网络允许同一网口出现多个源 MAC | 宿主机 `xnet` 作为 Pod 真实默认网关；跨节点直接 ARP 互通 | 单机 Agent 冒烟测试已通过；真实 Pod 连通性待验收 | [`xnet-macvlan.yaml`](examples/k8s/xnet-macvlan.yaml) |
| **[ipvlan L2](docs/ipvlan-l2.md)** | 节点处于**同一二层网络**，但底层限制单网口多 MAC（子接口与父接口共享 MAC） | Pod 使用静态邻居指向虚拟网关，父接口通过 `tc` 重定向回宿主机 `xnet` | 单机 Agent 冒烟测试已通过；真实 Pod 连通性待验收 | [`xnet-ipvlan.yaml`](examples/k8s/xnet-ipvlan.yaml) |
| **[ipvlan L3S](docs/ipvlan-l3s.md)** | 节点三层直连，追求更简洁的数据面（无虚拟网关、无 TC） | 节点间通过 `host-gw` 路由转发（要求各节点 IPv4 InternalIP 在父接口上直接可达） | **双节点 netns 测试已通过**（覆盖 `ADD`/`DEL`、同/跨节点连通性、出口 SNAT、模拟 ClusterIP DNAT） | [`xnet-ipvlan-l3s.yaml`](examples/k8s/xnet-ipvlan-l3s.yaml) |

> [!NOTE]
> **当前限制**
> - 仅支持 **IPv4**。[实验性 Kubernetes NetworkPolicy](docs/network-policy.md) 仅适用于 IPvLAN L3S；Helm 默认开启，普通 YAML 清单不启用。安装前须确认节点和工作负载满足策略要求。
> - 普通 ipvlan `l3` 模式仅保留在内部代码中，不可作为部署选项。
> - 双节点隔离环境中的模拟 ClusterIP 测试，不代表真实 `kube-proxy`、NodePort 或 HostPort 已完成验收。

---

## 快速开始

### 1. 本地构建与静态检查

在 Linux 环境中安装 Go（版本见 [`go.mod`](go.mod)）和 `make`，在仓库根目录执行（无需 root）：

```bash
make build   # 编译生成 bin/xnet 和 bin/xnetd
make check   # 检查格式与配置语法，运行 Go 单元测试、vet 和 CNI VERSION 冒烟检查
```

> [!TIP]
> `make check` 依赖 `jq`，不会执行需要 root 的网络测试。如果本机未安装 `jq`，可运行 `make test vet`。运行 `make help` 查看全部构建目标。

### 2. 部署到测试集群

**部署前检查清单：**

1. 集群为可回滚的 `kubeadm` 测试集群，且 `kube-proxy` 运行在 **`iptables` 模式**。
2. 每个节点的 `/opt/cni/bin` 已安装对应的标准 `macvlan` 或 `ipvlan` 插件，以及 `host-local` 和 `portmap`。
3. 已确认各节点的实际父网卡名，并准备好所有节点都能拉取的 XNet 镜像（见[镜像构建与推送](docs/development.md#镜像与参数说明)）。

> [!CAUTION]
> Helm 与 YAML 部署**共用资源名称和宿主机路径**。每个集群只能选择一种安装方式、一个数据面模式。切换前先停止或迁出旧 Pod、等待 CNI `DEL` 完成，卸载旧部署并确认宿主机无残留；不要用 Helm 直接接管已有的 YAML 部署。

#### 使用 Helm

Helm 默认使用 **IPvLAN L3S + 实验性 NetworkPolicy**。确认镜像支持 NetworkPolicy，且节点和 Pod 满足[启用条件](docs/network-policy.md#启用条件与安全要求)后，在仓库根目录执行（替换集群 context、镜像和父网卡名）：

```bash
helm install xnet ./charts/xnet --kube-context xnet-test -n kube-system \
  --set-string image=registry.example.com/xnet:dev-123,masterInterface=eth0
kubectl --context=xnet-test -n kube-system rollout status daemonset/kube-xnet-ds --timeout=2m
```

可通过 `--set networkPolicy.enabled=false` 关闭策略；选择 `ipvlan-l2` 或 `macvlan-bridge` 时必须同时关闭。配置、升级与卸载参见 [Helm 部署指南](docs/development.md#使用-helm-部署到测试集群)。

#### 使用 YAML

将所选清单中的 `image` 和 `-stick-cni-master` 改为实际值，并确认 `kubectl` 指向目标测试集群。以下以 **IPvLAN L2** 为例，其他模式替换 YAML 路径即可。三份 XNet 基础清单只选一份，不要对整个 `examples/k8s/` 目录执行 `kubectl apply -f`。

```bash
kubectl apply -f examples/k8s/xnet-ipvlan.yaml
kubectl -n kube-system rollout status daemonset/kube-xnet-ds --timeout=2m
```

使用 IPvLAN L3S 并按 [NetworkPolicy 指南](docs/network-policy.md#部署到测试集群)启用策略后，可在专用的 `demo` 测试命名空间单独试用 [`networkpolicy.yaml`](examples/k8s/networkpolicy.yaml)。

---

## 本地测试

无需搭建完整 Kubernetes 集群，即可在可回滚的 Linux 测试虚拟机上验证核心功能：

- **单机 Agent 冒烟测试**：运行 `make test-xnetd`，在独立网络命名空间内依次验证三种模式的接口创建、iptables/TC 规则和退出清理。详见[单机 xnetd 测试脚本](docs/development.md#单机-xnetd-测试脚本)。
- **双节点 ipvlan L3S 隔离测试**：运行 `ipvlan-l3-smoke.sh`，在模拟双节点环境中验证真实 `xnetd` + `xnet` CNI、host-gw 路由、Pod 互通、出口 SNAT 与模拟 Service DNAT。详见[双节点 ipvlan L3S 测试脚本](docs/development.md#双节点-ipvlan-l3s-测试脚本)。

---

## 文档导航

### 数据面详解

- [macvlan bridge](docs/macvlan-bridge.md) — 二层桥接模式地址规划、流量路径与排障
- [ipvlan L2](docs/ipvlan-l2.md) — 共享 MAC 下的虚拟网关、静态邻居与 TC 重定向原理
- [ipvlan L3S](docs/ipvlan-l3s.md) — 节点路由型数据面、host-gw 路由与本地 Service 回流 SNAT

### 开发与排障

- [开发与测试指南](docs/development.md) — 环境准备、构建部署、测试脚本、手工验收清单与排障手册

> 提交变更时，请在 PR 或提交说明中注明：**适用场景、已知限制、验证方式及未覆盖的行为**。

---

## 许可证

本项目采用 [Apache License 2.0](LICENSE) 许可协议。

> [!NOTE]
> 构建出的容器镜像默认不包含 `LICENSE` 文件；如需重新分发镜像，请随附许可证副本。
