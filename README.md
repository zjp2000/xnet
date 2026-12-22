# XNet

XNet 是一个基于 Linux **IPvLAN L3S** 的轻量级 Kubernetes CNI 网络插件。通过 Host-GW 路由实现无隧道封装的跨节点 Pod 通信，并提供基于 nftables 的实验性 Kubernetes NetworkPolicy 支持。

> [!WARNING]
> **当前处于实验阶段**，尚未完成真实 Kubernetes 集群的端到端验收。
> 部署 XNet 会修改宿主机的网卡、路由、IPv4 转发以及 `iptables` / `nftables` 规则。请仅在**可回滚的测试环境**中使用，切勿与现有 CNI 混用。

## 目录

- [核心组件](#核心组件)
- [核心特性与限制](#核心特性与限制)
- [快速开始](#快速开始)
- [本地测试](#本地测试)
- [文档导航](#文档导航)
- [许可证](#许可证)

---

## 核心组件

XNet 由两个二进制组成，分别负责**节点网络准备**与 **Pod 网络接入**：

| 组件 | 源码目录 | 职责说明 |
| --- | --- | --- |
| **`xnetd`**（Node Agent） | [`cmd/xnetd/`](cmd/xnetd/) | 以 DaemonSet 运行在每个节点。从 Kubernetes（`kubeadm-config` 与 Node 对象）或命令行参数获取 CIDR，配置宿主机数据面（`xnet` 接口、路由、NAT 规则），默认将节点子网配置发布到 `/run/xnet/subnet.json`。 |
| **`xnet`**（CNI 插件） | [`cmd/xnet/`](cmd/xnet/) | 由容器运行时调用。读取 `/run/xnet/subnet.json`，委托标准 `ipvlan` 插件以 L3S 模式创建 Pod 网卡，配置直连默认路由，并按缓存清理，并由 `host-local` 分配 IP。已实现 `ADD` 和 `DEL`（`CHECK` 暂未校验实际网络状态）。 |

---

## 核心特性与限制

- 固定 IPvLAN L3S 数据面；基于 NodeCIDR 的 host-local IPv4 IPAM。
- 同节点 Pod 直连；跨节点使用 Node Informer 动态维护 Host-GW 路由。
- iptables 出口 SNAT 与本地 Service Endpoint 回流 SNAT；Service DNAT 由 kube-proxy 负责。
- CNI ADD 失败回滚与基于委托缓存的幂等 DEL。
- 可选的 [实验性 NetworkPolicy](docs/network-policy.md)，在宿主机和 Pod netns 中使用 nftables 实施策略。Helm 默认开启，普通 YAML 和命令行默认关闭。
- Kubernetes 与 Standalone 启动方式；未指定父接口时自动发现默认路由接口。

**当前限制**：仅支持 IPv4；Host-GW 要求节点 IPv4 InternalIP 在父接口上直接可达；出口 SNAT 仅覆盖 CNI 父接口；CNI CHECK 未实现实际校验。双节点隔离测试覆盖基础连通性、模拟 ClusterIP、策略及回滚，但不代表真实集群的 NodePort、HostPort、重启恢复等已经完成验收。

架构与包转发路径详见 [数据面设计](docs/datapath.md)。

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
2. 每个节点的 `/opt/cni/bin` 已安装标准 `ipvlan` 插件，以及 `host-local` 和 `portmap`。
3. 已确认各节点的实际父网卡名，并准备好所有节点都能拉取的 XNet 镜像（见[镜像构建与推送](docs/development.md#镜像与参数说明)）。

> [!CAUTION]
> Helm 与 YAML 部署**共用资源名称和宿主机路径**。每个集群只能选择一种安装方式。新版本不兼容旧多数据面配置，必须按[旧版本迁移指南](docs/development.md#旧版本迁移)先停止或迁出旧 Pod、等待 CNI `DEL` 完成、卸载旧部署并确认宿主机无残留；不要用 Helm 直接接管已有的 YAML 部署。

#### 使用 Helm

Helm 默认使用 **IPvLAN L3S + 实验性 NetworkPolicy**。确认镜像支持 NetworkPolicy，且节点和 Pod 满足[启用条件](docs/network-policy.md#启用条件与安全要求)后，在仓库根目录执行（替换集群 context、镜像和父网卡名）：

```bash
helm install xnet ./charts/xnet --kube-context xnet-test -n kube-system \
  --set-string image=registry.example.com/xnet:dev-123,masterInterface=eth0
kubectl --context=xnet-test -n kube-system rollout status daemonset/kube-xnet-ds --timeout=2m
```

可通过 `--set networkPolicy.enabled=false` 关闭策略。配置、升级与卸载参见 [Helm 部署指南](docs/development.md#使用-helm-部署到测试集群)。

#### 使用 YAML

将 [`examples/k8s/xnet.yaml`](examples/k8s/xnet.yaml)（指向 `base/xnet.yaml`）中的 `image` 和 `-master-interface` 改为实际值，并确认 `kubectl` 指向目标测试集群。不要对整个 `examples/k8s/` 目录执行 `kubectl apply -f`。

```bash
kubectl apply -f examples/k8s/xnet.yaml
kubectl -n kube-system rollout status daemonset/kube-xnet-ds --timeout=2m
```

若需要 NetworkPolicy，在满足[策略安全要求](docs/network-policy.md#启用条件与安全要求)后改为使用 Kustomize 覆盖清单（不要在存量 Pod 上直接滚动开启）：

```bash
kubectl apply -k examples/k8s/network-policy/
```

启用策略后，可在专用的 `demo` 测试命名空间单独试用 [`networkpolicy.yaml`](examples/k8s/networkpolicy.yaml)。

---

## 本地测试

无需搭建完整 Kubernetes 集群，即可在可回滚的 Linux 测试虚拟机上验证核心功能：

- **单机 Agent 冒烟测试**：运行 `make test-xnetd`，在独立网络命名空间内验证 L3S 接口、两条 NAT 规则、重复启停、非法配置及退出清理。详见[单机 xnetd 测试脚本](docs/development.md#单机-xnetd-测试脚本)。
- **双节点 ipvlan L3S 隔离测试**：运行 `make test-netns`，在模拟双节点环境中验证真实 `xnetd` + `xnet` CNI、host-gw 路由、Pod 互通、出口 SNAT 与模拟 Service DNAT。详见[双节点 IPvLAN L3S 测试脚本](docs/development.md#双节点-ipvlan-l3s-测试脚本)。
- **策略回归测试**：运行 `make test-policy-hooks` 和 `make test-network-policy`，验证 nftables 挂点、同/跨节点策略及动态规则收敛。

---

## 文档导航

- [IPvLAN L3S 数据面](docs/datapath.md) — 地址规划、Host-GW、Netfilter 路径与本地 Service 回流 SNAT
- [NetworkPolicy 指南](docs/network-policy.md) — 策略语义、安全约束、部署与排障

### 开发与排障

- [开发与测试指南](docs/development.md) — 环境准备、构建部署、测试脚本、手工验收清单与排障手册

> 提交变更时，请在 PR 或提交说明中注明：**适用场景、已知限制、验证方式及未覆盖的行为**。

---

## 许可证

本项目采用 [Apache License 2.0](LICENSE) 许可协议。

> [!NOTE]
> 构建出的容器镜像默认不包含 `LICENSE` 文件；如需重新分发镜像，请随附许可证副本。
