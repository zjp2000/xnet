# XNet

XNet 是一个面向 Kubernetes 的 CNI 网络插件项目，目标是通过 Linux 原生网络能力构建轻量、可观测、便于扩展的 Pod 网络，并作为持续学习 Kubernetes 网络、CNI 与节点 Agent 开发的工程项目。

> **项目状态：首版实验基线。** 构建和无特权测试不等于真实网络已验证，请勿直接部署到生产节点。

## 项目目标

- 以 CNI 标准为入口，为 Pod 配置网络，并正确处理 ADD、DEL、CHECK 等生命周期操作。
- 先支持基于 Linux macvlan、ipvlan 的节点内网络接入，逐步完善地址管理和节点协同。
- 逐步完善 ipvlan L3/L3S、跨节点 host-gw 路由以及 Kubernetes NetworkPolicy。
- 保持实现简洁、职责清楚，并通过测试和可复现的实验验证网络行为与性能。
- 通过 Node Agent 管理节点侧网络准备与配置；当前不引入 Operator/CRD，优先保持组件精简。

## 设计方向

XNet 由两个组件组成：

- [**CNI 插件 `xnet`**](cmd/xnet/)：读取节点子网配置，将 `ADD` / `DEL` 委托给标准 `macvlan` 或 `ipvlan` 插件，由 `host-local` 分配地址。`CHECK` 目前为空实现。
- [**节点 Agent `xnetd`**](cmd/xnetd/)：从显式参数或 kubeadm 配置取 CIDR，准备宿主机接口和规则，并写出 `/run/xnet/subnet.json`。提供 DaemonSet 示例。

当前数据面仅支持 IPv4。IPvLAN L3/L3S 与 host-gw 已实现，并通过隔离网络命名空间的双节点测试；真实 Kubernetes 集群仍待验收。NetworkPolicy 尚未实现。

## 功能规划

| 能力 | XNet 当前状态 | 规划 |
| --- | --- | --- |
| CNI 生命周期 | 已实现 `ADD` / `DEL`，`CHECK` 为空实现 | 验证回滚、清理与重试 |
| macvlan / ipvlan L2 | 委托配置已测试，连通性待测 | 在隔离环境验收 |
| ipvlan L3/L3S | 已实现，隔离环境通过 CNI、Pod 连通性和清理测试；L3S 额外验证出口 NAT | 真实集群验收 |
| 跨节点 host-gw 路由 | 已实现，监听所有 Node 并协调远端路由 | 验证真实集群收敛及故障恢复 |
| NetworkPolicy | 尚未实现 | 后续阶段 |
| 节点 Agent | 已实现，集群部署待测 | 验证启动、重启与清理 |

## IPvLAN L3/L3S 试用

直接选择 [IPvLAN L3 清单](script/kube-deploy/xnet-ipvlan-l3.yaml) 或 [IPvLAN L3S 清单](script/kube-deploy/xnet-ipvlan-l3s.yaml)（推荐），无需修改 L2 清单。L3/L3S 使用每节点 PodCIDR 掩码、无网关默认路由和 host-gw；节点的 IPv4 InternalIP 必须在选定父接口上直接可达。普通 `l3` 不提供出口 NAT/Service 保证；需要 NAT 时使用 `l3s`。不同模式不能在同一父接口混用，切换前应清理旧 Pod 和数据面。

隔离测试和限制详见[开发与测试指南](docs/development.md#双节点-ipvlan-l3l3s-测试脚本)。

## 构建

在装有 Go 和 Make 的 Linux 上运行：

```bash
make         # 构建 bin/xnet 和 bin/xnetd
make fmt     # 格式化 Go 源码
make check   # 检查 Go 格式和配置语法，运行 Go 测试、vet 和 CNI VERSION（需要 jq，无需 root）
```

未安装 `jq` 时可单独运行 `make test vet`。`make clean` 只删除 `bin/xnet` 和 `bin/xnetd`，也可继续用 `./build.sh` 构建。运行 `make help` 查看所有目标；有 Docker 时可用 `make image` 构建镜像，再用 `make push` 推送到 `192.168.20.1`。部署示例和注意事项见[开发与测试指南](docs/development.md)。

在 Linux 测试虚拟机中，用 [`make test-xnetd`](docs/development.md#单机-xnetd-测试脚本) 验证 Agent 启动和退出清理，无需 Kubernetes。

## 许可证

本项目采用 [Apache 2.0](LICENSE) 许可证。镜像本身不包含许可证文件；重新分发镜像时，请同时提供许可证副本。

## 开发文档

- [架构草案](docs/architecture.md)：组件职责、CNI 生命周期与待定设计点。
- [开发路线图](docs/roadmap.md)：分阶段目标和验收标准。
- [开发与测试指南](docs/development.md)：建议的本地开发流程、测试层次和调试检查项。

## 贡献与状态

项目仍在起步阶段，目录结构、API、网络配置格式和数据面实现都可能调整。提交实现时，请同时说明适用场景、限制、测试方式及尚未覆盖的行为；不要将未验证的网络能力或性能数据描述为已支持。
