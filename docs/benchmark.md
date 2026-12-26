# CNI 数据面性能测试

测试日期：2026-12-26（UTC）。四种 CNI 均在同一组 Kubernetes 1.35.10 VM 中分别从无主 CNI 基线安装；每组结束后恢复基线，最后恢复并验收测试开始前保存的 R 状态。原始 iperf3 JSON、ping 输出和校验清单保存在管理机私有目录，仓库只包含汇总结果。

## 结果

| CNI | 同节点 1 流 (Gbit/s) | 跨节点 1 流 (Gbit/s) | 同节点 8 流 (Gbit/s) | 跨节点 8 流 (Gbit/s) | 同节点 RTT (ms) | 跨节点 RTT (ms) |
|---|---:|---:|---:|---:|---:|---:|
| XNet | 23.098 | 20.147 | 61.289 | 17.514 | 0.028 | 0.229 |
| Flannel host-gw | 23.489 | 19.375 | 61.197 | 17.000 | 0.027 | 0.248 |
| Calico | 16.768 | 16.770 | 52.424 | 16.598 | 0.047 | 0.247 |
| Cilium | 20.343 | 16.616 | 65.093 | 16.788 | 0.036 | 0.246 |

RTT 是每轮 1000 个 ICMP echo 的平均值；表中是五轮平均值的中位数。表内 TCP 数值是接收端 Gbit/s 的五轮中位数。所有 ping 轮次均为 0% 丢包。

### 五轮原始统计

每个 TCP 场景的每轮值是该轮 30 秒 iperf3 接收端速率；RTT 每轮值是 1000 个 ping 的平均 RTT。表末给出五轮的最小值、中位数和最大值。

### XNet

| 指标 | 第 1 轮 | 第 2 轮 | 第 3 轮 | 第 4 轮 | 第 5 轮 | 最小值 | 中位数 | 最大值 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 同节点 TCP 1 流 (Gbit/s) | 23.098 | 23.163 | 23.000 | 22.410 | 23.308 | 22.410 | 23.098 | 23.308 |
| 跨节点 TCP 1 流 (Gbit/s) | 20.147 | 19.836 | 20.974 | 20.345 | 19.139 | 19.139 | 20.147 | 20.974 |
| 同节点 TCP 8 流 (Gbit/s) | 62.249 | 58.834 | 61.784 | 58.673 | 61.289 | 58.673 | 61.289 | 62.249 |
| 跨节点 TCP 8 流 (Gbit/s) | 17.555 | 17.554 | 17.396 | 17.484 | 17.514 | 17.396 | 17.514 | 17.555 |
| 同节点 ICMP RTT (ms) | 0.028 | 0.027 | 0.028 | 0.029 | 0.028 | 0.027 | 0.028 | 0.029 |
| 跨节点 ICMP RTT (ms) | 0.238 | 0.225 | 0.229 | 0.237 | 0.229 | 0.225 | 0.229 | 0.238 |

### Flannel

| 指标 | 第 1 轮 | 第 2 轮 | 第 3 轮 | 第 4 轮 | 第 5 轮 | 最小值 | 中位数 | 最大值 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 同节点 TCP 1 流 (Gbit/s) | 23.725 | 23.489 | 23.013 | 23.365 | 23.509 | 23.013 | 23.489 | 23.725 |
| 跨节点 TCP 1 流 (Gbit/s) | 18.146 | 19.510 | 19.745 | 19.375 | 18.568 | 18.146 | 19.375 | 19.745 |
| 同节点 TCP 8 流 (Gbit/s) | 61.197 | 60.444 | 61.438 | 59.951 | 61.530 | 59.951 | 61.197 | 61.530 |
| 跨节点 TCP 8 流 (Gbit/s) | 16.876 | 17.068 | 16.974 | 17.060 | 17.000 | 16.876 | 17.000 | 17.068 |
| 同节点 ICMP RTT (ms) | 0.027 | 0.027 | 0.028 | 0.027 | 0.027 | 0.027 | 0.027 | 0.028 |
| 跨节点 ICMP RTT (ms) | 0.248 | 0.225 | 0.250 | 0.249 | 0.241 | 0.225 | 0.248 | 0.250 |

### Calico

| 指标 | 第 1 轮 | 第 2 轮 | 第 3 轮 | 第 4 轮 | 第 5 轮 | 最小值 | 中位数 | 最大值 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 同节点 TCP 1 流 (Gbit/s) | 17.250 | 16.519 | 16.894 | 16.722 | 16.768 | 16.519 | 16.768 | 17.250 |
| 跨节点 TCP 1 流 (Gbit/s) | 16.850 | 16.936 | 16.770 | 16.082 | 16.426 | 16.082 | 16.770 | 16.936 |
| 同节点 TCP 8 流 (Gbit/s) | 52.253 | 53.426 | 51.120 | 52.927 | 52.424 | 51.120 | 52.424 | 53.426 |
| 跨节点 TCP 8 流 (Gbit/s) | 16.223 | 16.598 | 16.437 | 16.672 | 16.713 | 16.223 | 16.598 | 16.713 |
| 同节点 ICMP RTT (ms) | 0.047 | 0.047 | 0.047 | 0.047 | 0.049 | 0.047 | 0.047 | 0.049 |
| 跨节点 ICMP RTT (ms) | 0.256 | 0.247 | 0.247 | 0.249 | 0.246 | 0.246 | 0.247 | 0.256 |

### Cilium

| 指标 | 第 1 轮 | 第 2 轮 | 第 3 轮 | 第 4 轮 | 第 5 轮 | 最小值 | 中位数 | 最大值 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 同节点 TCP 1 流 (Gbit/s) | 20.436 | 20.382 | 20.174 | 20.119 | 20.343 | 20.119 | 20.343 | 20.436 |
| 跨节点 TCP 1 流 (Gbit/s) | 16.616 | 16.855 | 17.084 | 16.585 | 16.610 | 16.585 | 16.616 | 17.084 |
| 同节点 TCP 8 流 (Gbit/s) | 64.730 | 62.540 | 66.185 | 65.093 | 65.323 | 62.540 | 65.093 | 66.185 |
| 跨节点 TCP 8 流 (Gbit/s) | 16.788 | 16.841 | 16.857 | 16.680 | 16.655 | 16.655 | 16.788 | 16.857 |
| 同节点 ICMP RTT (ms) | 0.036 | 0.036 | 0.036 | 0.036 | 0.037 | 0.036 | 0.036 | 0.037 |
| 跨节点 ICMP RTT (ms) | 0.241 | 0.242 | 0.246 | 0.252 | 0.249 | 0.241 | 0.246 | 0.252 |

## 环境与路径

- Kubernetes v1.35.10、Debian 12、Linux 6.1.0-49-amd64、containerd 2.4.2，kube-proxy 原生 nftables 模式。三台节点的 nftables/libnftables1 均为 1.0.6-2+deb12u2+xnet1。
- 每台 VM 为 4 vCPU、8 GiB；VirtIO 单队列，节点父接口和测试 Pod 接口 MTU 均为 1500。两台 Worker 位于同一台 PVE 主机，因此“跨节点”是跨 VM 流量，不代表跨物理机结果。
- W1 固定作为发起端。两个服务端分别在 W1 和 W2；只连接 Pod IPv4 地址，不经过 Service、DNS、Ingress 或 hostNetwork。节点路由检查确认远端 PodCIDR 的下一跳是对端 Worker 的 InternalIP。
- 每种 CNI 都使用同一个 netshoot 镜像：`docker.io/nicolaka/netshoot@sha256:5a21d467fed653554bdc483ca5e7e866805c5b4c8f7ecb195a43f778c8d02fb8`。iperf3 为 3.16，iputils ping 为 20240117。
- 测试 namespace 没有 NetworkPolicy，测试 Pod 没有被其他策略选中。每组的 client、local、remote 三个 Pod 都固定在指定 Worker 上，使用同一镜像、非 hostNetwork、drop ALL capability，并且没有重启。

## CNI 版本与配置

- **XNet**：源代码提交 `cfa43564fee028178697055ce7072cd9789eed45`，策略开启，父接口 `eth0`。本地构建的 amd64 镜像 Docker image ID 为 `sha256:71e4e8bfc2dee66abc6c15c25c1094ddcd974f48c1fb2b937b82d485eda57ba8`。部署参数为 `MASTER_INTERFACE=eth0 NETWORK_POLICY=true`。
- **Flannel**：v0.29.0，CNI plugin v1.10.0-flannel1，backend 为 host-gw；没有 VXLAN 隧道。`kube-flannel-cfg` 使用 `Network=10.244.0.0/16`、`Backend={"Type":"host-gw"}`。
  - flanneld manifest digest：`sha256:96ce7f7af844ec4589a22d9916c7022d6f80c132b368d95155153eef9514a283`
  - CNI plugin manifest digest：`sha256:f24a3e3ecb51458a6c0ab6e7496a2fe0e1832798a1bc47712c621cee845d54ac`
- **Calico**：v3.33.1，Tigera Operator v1.44.1，原生 nftables、BGP node-to-node mesh，IPPool encapsulation 为 None，blockSize 26。实测 IPIP 和 VXLAN 均为 Never，所有 BGP peer 为 Established。Calico 的 Pod IP 由自身 IPAM 从集群 Pod 网段分配，不要求与 Node.spec.podCIDR 分块相同。
  - `Installation` 使用 `linuxDataplane: Nftables`、`bgp: Enabled`、`cidr: 10.244.0.0/16`、`encapsulation: None`、`natOutgoing: Enabled`、`nodeSelector: all()`。
  - calico/node：`sha256:130a90a5b429eae4d9f682e6480e31a907a124d774eda7c1d0272ae897ccc56d`
  - calico/calico：`sha256:c8b397f3be89eb1fa802f92e45f6bad0b37875ff1a6e42354d0cb2feeb76d6cf`
  - third-party CNI plugins：`sha256:b8e6d42ed564abc78b2546f71aacf0216fb8eb49659edf88946b87d275d9f28d`
  - 此集群没有提供 Calico v3 CRD 所需的 MutatingAdmissionPolicy API。首次 v3 CRD 安装尝试在采样前失败并清理；最终改用 v3.33.1 的 `crd.projectcalico.org.v1` chart，开启 Calico API Server 后全部 TigeraStatus 均 Available，再开始采样。该安装修正没有重测或丢弃任何正式样本。
- **Cilium**：v1.20.6，IPAM Kubernetes、native routing、auto direct node routes、veth datapath、MTU 1500、kubeProxyReplacement false。关键 Helm 参数为 `routingMode=native`、`autoDirectNodeRoutes=true`、`ipam.mode=kubernetes`、`ipv4NativeRoutingCIDR=10.244.0.0/16`、`bpf.datapathMode=veth`。Cilium Hubble 和 chart 默认 Envoy 组件保持启用；运行时状态确认三节点均 Native、veth、kube-proxy replacement 关闭。
  - chart OCI digest：`sha256:f80f4a768cbf51123d989f9efcb3185143b8e372d5913a4c8ac70c090b414708`
  - cilium：`sha256:1c74d06a0214bb81b427a4b1f975834664348aad8519b0a1b070b90a0db6fee7`
  - operator-generic：`sha256:f921e4fa5085f5b9f4d58778e41abe523c67ddc06903968c28554506fb37ad6c`
  - cilium-envoy：`sha256:1e8c95f83ea8b4837790e8277d0cacf585e8dfca29bcb0807967bc1a2c6e8411`

## 部署配置摘要

每次只安装一组插件。下面的片段记录本次实际配置；镜像使用上一节的锁定 digest。

XNet 使用本仓库部署接口，镜像先提供给三台节点：

```bash
make deploy K8S_CONTEXT="$CTX" IMAGE="$XNET_IMAGE" MASTER_INTERFACE=eth0 NETWORK_POLICY=true
```

Flannel v0.29.0 官方 manifest 中的 `kube-flannel-cfg.data["net-conf.json"]`：

```json
{"Network":"10.244.0.0/16","EnableNFTables":false,"Backend":{"Type":"host-gw"}}
```

Calico 的 Installation 关键字段：

```yaml
spec:
  calicoNetwork:
    linuxDataplane: Nftables
    bgp: Enabled
    ipPools:
      - cidr: 10.244.0.0/16
        encapsulation: None
        natOutgoing: Enabled
        nodeSelector: all()
```

本环境同时启用默认 Calico API Server。CRD 先从 v3.33.1 的 `crd.projectcalico.org.v1` chart 安装，再安装同版本 Tigera Operator。

Cilium v1.20.6 使用以下 Helm 参数：

```bash
helm install cilium oci://quay.io/cilium/charts/cilium --version 1.20.6 \
  --namespace kube-system --set routingMode=native \
  --set autoDirectNodeRoutes=true --set ipam.mode=kubernetes \
  --set-string ipv4NativeRoutingCIDR=10.244.0.0/16 \
  --set kubeProxyReplacement=false --set bpf.datapathMode=veth \
  --set MTU=1500 --wait --timeout 10m
```

## 测量与复现

每个 CNI 有 3 个普通 Pod：client 在 W1，local 服务端在 W1，remote 服务端在 W2。准备阶段先确认 Pod placement、地址、镜像和 MTU，验证两条路径连通后稳定 60 秒。

每组固定五轮；每轮先测 local 再测 remote。对每个目标依次运行：

- ping：56 字节载荷、20 ms 间隔、1000 个 echo，记录该轮平均 RTT。
- TCP 单流：iperf3 一条流，预热 3 秒，计时 30 秒。
- TCP 八流：iperf3 八条并发流，同样预热 3 秒、计时 30 秒。

吞吐从 iperf3 JSON 的 `end.sum_received.bits_per_second` 读取并除以 10⁹。结果按五个轮次排序取中位数，同时保留 min/max；不挑选单次峰值。任何丢包、超时、Pod 重启、测量失败或路径改变都使该组结果不合格。

仓库中的 [采集脚本](../hack/benchmark.sh) 只负责测试 Pod 和数据采集，不负责安装 CNI 或操作快照。集群管理员应先安装并核验单个 CNI，再执行：

```bash
export CTX='<kubectl context>'
export CLUSTER_UID='<kube-system namespace UID>'
export W1='<W1 Node name>' W2='<W2 Node name>'
export IMAGE='docker.io/nicolaka/netshoot@sha256:5a21d467fed653554bdc483ca5e7e866805c5b4c8f7ecb195a43f778c8d02fb8'
export OUT='<本次专用绝对路径>'

bash hack/benchmark.sh xnet prepare
# 核验真实路径、MTU 和 CNI 状态，稳定 60 秒
bash hack/benchmark.sh xnet run
bash hack/benchmark.sh xnet clean
```

依次用 `flannel`、`calico`、`cilium` 替换脚本参数。每组必须从相同的干净 CNI 基线启动；在有一致性快照或可验证备份的前提下切换。每组原始文件应分别保留在 `$OUT/<cni>/raw/`，每组需有 20 个 iperf3 JSON、10 个 ping 输出和 30 行 `samples.tsv`。采集程序会拒绝集群 UID 不一致或 Pod 身份变化，并且不自动删除失败现场。

## 观察范围

结果只描述这台 PVE 主机上的这组 VM、内核、网卡和插件配置。跨节点 RTT 与单流 TCP 的五轮范围有重叠；八流跨节点数据也接近。测试次数有限，且 CNI 安装组件和默认功能不同，因此不据此宣称稳定的整体排名，也不把差异归因于某一种接口、BPF、nftables 或策略实现。需要评估其他物理网络、内核、集群规模或策略负载时，应在对应环境重新测量。

本次安装准备中 Calico v3 CRD 路径因集群未提供 MutatingAdmissionPolicy API 失败；在采样前清理并改用 v1 CRD chart 后成功。正式采样没有异常轮次或重试。收尾时控制面 guest 的 ACPI 关机、PVE shutdown 和 SSH 均无响应；用 PVE `qm stop` 停止后整批恢复 R，并核验 kube-system UID、三台 kube-proxy healthz 和 nft 查询成功。R 当前保持运行，三台 Node NotReady 仅因未安装主 CNI，CoreDNS Pending，测试 namespace 全部删除。原始测量数据不随仓库公开。
