# 在 kubeadm 测试集群部署 XNet

[项目首页](../README.md) · [故障排查](troubleshooting.md) · [安全停用](#安全停用步骤)

本文使用默认 Release `xnet`、Namespace `kube-system`。所有 Make 命令都在仓库根目录执行。若只想在本机体验，请用[独立 kind 集群](../README.md#快速体验)。

## 部署前

- 使用专用的 IPv4 Linux kubeadm 测试集群。Node 已分配 `spec.podCIDR`，`kube-system/kubeadm-config` 提供 Pod 和 Service 网段。
- 节点的 IPv4 InternalIP 必须能经其他节点的父接口直接到达，节点 PodCIDR 互不重叠。XNet 不做隧道或路由传播。
- 使用 Linux 5.13+、支持 IPvLAN L3S、conntrack 和原生 nftables 的节点，并预先启用 IPv4 转发（`net.ipv4.ip_forward=1`）。所有部署都需要可用的 `nft`（镜像内置）。启用策略还需 `setns`。Service 使用原生 nftables kube-proxy，由集群管理员配置。XNet 不读取或修改 kube-proxy 配置。
- 容器运行时的 CNI 二进制目录应为 `/opt/cni/bin`，配置目录应为 `/etc/cni/net.d`。镜像内置官方 `ipvlan` 和 `host-local`。Helm 部署时 Agent 自动补装缺失插件，复用已有且支持 CNI 1.0.0 的插件。如果已有插件不兼容，Agent 会报错并停止初始化，不会覆盖它。
- 不能与其他主 CNI 混用。启用策略时，CRI 必须传递 Pod 身份并将 Pod netns 放在 `/run/netns`（其他路径需相应修改 Chart 模板，并保持宿主机与容器内路径一致）。所有通过 XNet 接入的容器（包括集群插件）均须满足[安全要求](network-policy.md#权限和安全要求)。

### 管理机检查

```bash
export K8S_CONTEXT=xnet-test
kubectl --context="$K8S_CONTEXT" get nodes -o wide
kubectl --context="$K8S_CONTEXT" get nodes -o custom-columns=NAME:.metadata.name,PODCIDR:.spec.podCIDR
kubectl --context="$K8S_CONTEXT" -n kube-system get cm kubeadm-config -o yaml
kubectl --context="$K8S_CONTEXT" -n kube-system get cm kube-proxy -o yaml
```

核对各节点 PodCIDR 都在集群 podSubnet 内且彼此不重叠，serviceSubnet 与 Pod 网络分离。核对 kube-proxy 的模式，并在安装后检查实际规则。尚未安装主 CNI 时节点可能尚未 Ready。

### 每个节点检查

以下命令在宿主机执行。替换父接口和对端地址，分别从两个方向检查。

```bash
ip -4 addr show dev ens192
ip -4 route get 192.0.2.102
ip -4 route show table main proto 200
sysctl net.ipv4.ip_forward
sudo ls -la /etc/cni/net.d /opt/cni/bin
```

对端应经指定父接口直达，不应依赖中间网关。**IPv4 main 表的非默认 protocol 200 路由必须由 XNet 独占**。发现已有条目先核实归属，同时检查远端 PodCIDR 是否有冲突路由。禁止其他管理器并发写入这些前缀。

## 构建与安装

使用[仓库 Chart](../charts/xnet/)部署。将镜像仓库、唯一标签、上下文与接口名换成实际值。先确认所有节点都能拉取该镜像。拉取策略为 `IfNotPresent`。

```bash
export IMAGE=registry.example.com/xnet:lab-001
make image IMAGE="$IMAGE"
make push IMAGE="$IMAGE"
make deploy IMAGE="$IMAGE" K8S_CONTEXT="$K8S_CONTEXT" MASTER_INTERFACE=ens192
```

只需要基础网络时，在首次 `make deploy` 的同一行加 `NETWORK_POLICY=false`。不支持原地切换模式。安装时 Agent 准备插件，待节点网络与所需的策略就绪后再发布配置。遇到不兼容的共享插件时先处理兼容性问题，避免直接覆盖节点已有文件。

## 安装后验证

```bash
kubectl --context="$K8S_CONTEXT" -n kube-system rollout status ds/kube-xnet-ds --timeout=5m
kubectl --context="$K8S_CONTEXT" -n kube-system get pods -l app=xnet -o wide
kubectl --context="$K8S_CONTEXT" get nodes -o wide
kubectl --context="$K8S_CONTEXT" get pods -A -o wide
```

1. 对照目标节点确认 Agent 均就绪，检查系统 Pod 是否成功创建网络。启用策略时，系统 Pod 也必须满足容器权限要求。
2. 在每个节点执行下列检查。`xnet` 应持有本机 NodeCIDR 的首个可用地址。具备有效下一跳的远端网段应各有对应路由。单节点通常没有远端路由。
3. 再用[策略实验](../examples/network-policy/README.md)验证实际请求。关闭策略时只验证基线连通性，跳过隔离步骤。

```bash
sudo cat /run/xnet/subnet.json
sudo cat /etc/cni/net.d/10-xnet.conflist
ip -4 addr show dev xnet
ip -4 route show table main proto 200
sudo nft list table ip xnet_nat
sudo nft list table ip kube-proxy
# 仅策略开启时
sudo nft list table inet xnet_policy
```

## 镜像与部署参数

构建和部署命令见 [构建与安装](#构建与安装)。默认 `IMAGE_REPO=xnet`、`IMAGE_TAG` 为 Git 短提交号（无 Git 时为 `dev`），只可用于构建。推送与部署均需显式给出 `IMAGE`。`make uninstall K8S_CONTEXT=xnet-test` 只完成 Helm 阶段。按[安全停用步骤](deployment.md#安全停用步骤)先完成 Pod 的 CNI DEL，再于 Helm 卸载后逐节点显式清理路由与策略表。

| 部署变量 | 默认值 / 说明 |
| --- | --- |
| `K8S_CONTEXT` | 必填。校验存在，不切换 kubeconfig 当前 Context |
| `HELM_RELEASE`、`NAMESPACE` | `xnet`、`kube-system`。Chart 资源名固定，每集群一套 |
| `MASTER_INTERFACE` | `eth0`。各节点应使用相同的父接口名 |
| `NETWORK_POLICY` | `true`。基础部署可显式设 `false`。拒绝原地切换现有 Release 的模式 |
| `HELM_TIMEOUT` | `5m`。安装后另等待 DaemonSet rollout |

只在实验环境直接运行 `xnetd`。`-master-interface` 留空时自动查找 IPv4 默认路由的接口。`-subnet-file` 默认 `/run/xnet/subnet.json`。`-kubeconfig-file` 可用于显式 Kubernetes API 配置。Agent 总是从 Kubernetes 获取 CIDR。通过 `-network-policy=false` 可关闭策略，但仍需 `nft`。直接运行默认不安装 CNI。只有显式设置 `XNET_INSTALL_CNI=true` 才启用，Helm 已设置，Integration 明确关闭。

## 安全停用步骤

1. 记录所有运行过 XNet 的节点和镜像（建议记录镜像摘要），在节点预留同版本 `xnetd` 或缓存镜像。停止向相关节点调度，回收或迁出使用 XNet 的 Pod（包括系统 Pod），确认 kubelet 已完成 CNI DEL、Endpoint 和委托缓存已撤下、IPAM 租约已释放。不要先删 CNI 文件。
2. 执行 `make uninstall K8S_CONTEXT=xnet-test`（非默认 Release 或 Namespace 时传 `HELM_RELEASE`、`NAMESPACE`），确认每个目标节点的 Agent 都已停止，不会重写路由。**这只完成 Helm 阶段**，也不要依赖 SIGTERM 或仅执行 `helm uninstall` 来回收路由。把不可达或无法确认停止的节点列为待处理。
3. 在**每个目标节点的宿主机网络命名空间**执行 `sudo ip -4 route show table main proto 200`，确认协议号由 XNet 独占。归属有疑问时停止自动清理并人工核对。确认后选用以下一个命令。不要在管理机直接运行：

   ```bash
   # 节点上事先保留的同版本二进制
   sudo /path/to/xnetd cleanup-routes

   # 支持 Docker 的节点：使用已缓存的同版本镜像，不拉取镜像
   sudo docker run --rm --pull=never --network host --cap-drop ALL --cap-add NET_ADMIN \
     --entrypoint /bin/xnetd "$XNET_IMAGE" cleanup-routes

   sudo ip -4 route show table main proto 200
   ```

   命令无需 kubeconfig、默认网关、节点名或 CNI 配置，只删除并复查本命名空间 IPv4 main 表的非默认 protocol 200 路由。其他路由和设备、NAT、CNI、策略都不动。查询失败、存在无法安全识别的条目或清理后仍残留时返回非零。记录未完成节点，排除问题后可重复执行。**不要执行 `ip route flush table main`。**
4. 核对节点的 XNet 接口、CNI 文件和 `ip xnet_nat` 表，强制终止或离线的节点单独检查。如启用过策略，先确认已无使用 XNet 的 Pod、Agent 已停止且策略表仍存在，再用 `sudo nft delete table inet xnet_policy` 删除自有策略表。登记目录为空时可用 `rmdir` 删除。非空先查 DEL 状态，不清空全局 ruleset 或 IPAM 目录。共享插件和 kube-proxy 保留。
5. 如需更改开关，停用完成后按目标配置重新部署，再创建 Pod。旧版 Agent 退出可能仍会清路由。升级混跑或回退前先在隔离环境验证相应版本的行为，不要把回退当作无中断操作。
