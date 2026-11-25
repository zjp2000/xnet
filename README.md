# XNet

XNet 是一个面向 Kubernetes 的 CNI 网络插件项目，目标是通过 Linux 原生网络能力构建轻量、可观测、便于扩展的 Pod 网络，并作为持续学习 Kubernetes 网络、CNI 与节点 Agent 开发的工程项目。

> **项目状态：首版实验基线。** CNI 插件和节点 Agent 已从 Glue 移植。构建和无特权测试不等于真实网络已验证，请勿直接部署到生产节点。

## 项目目标

- 以 CNI 标准为入口，为 Pod 配置网络，并正确处理 ADD、DEL、CHECK 等生命周期操作。
- 先支持基于 Linux macvlan、ipvlan 的节点内网络接入，逐步完善地址管理和节点协同。
- 后续探索 ipvlan L3、跨节点通信以及 Kubernetes NetworkPolicy。
- 保持实现简洁、职责清楚，并通过测试和可复现的实验验证网络行为与性能。
- 通过 Node Agent 管理节点侧网络准备与配置；当前不引入 Operator/CRD，优先保持组件精简。

## 设计方向

XNet 首版沿用 Glue 的组件划分：

- [**CNI 插件 `xnet`**](cmd/xnet/)：读取节点子网配置，将 `ADD` / `DEL` 委托给标准 `macvlan` 或 `ipvlan` 插件，由 `host-local` 分配地址。`CHECK` 沿用上游空实现。
- [**节点 Agent `xnetd`**](cmd/xnetd/)：从显式参数或 kubeadm 配置取 CIDR，准备宿主机接口和规则，并写出 `/run/xnet/subnet.json`。提供 DaemonSet 示例。

首版保留 Glue 的 IPv4 数据面。host-gw 路由和 NetworkPolicy 是后续规划，未在本版实现。

## 功能规划

| 能力 | XNet 当前状态 | 规划 |
| --- | --- | --- |
| CNI 生命周期 | 已移植 `ADD` / `DEL`，`CHECK` 为空实现 | 验证回滚、清理与重试 |
| macvlan / ipvlan L2 | 已移植，委托配置已测试，连通性待测 | 在隔离环境验收 |
| ipvlan L3 | 保留上游模式选项，未验收 | 后续验证 |
| 跨节点 host-gw 路由 | 尚未实现 | 后续实现与验证 |
| NetworkPolicy | 尚未实现 | 后续阶段 |
| 节点 Agent | 已移植，集群部署待测 | 验证启动、重启与清理 |

## 构建

在装有 Go 和 Make 的 Linux 上运行：

```bash
make         # 构建 bin/xnet 和 bin/xnetd
make check   # Go 测试、vet、Shell 和 JSON 配置语法检查（需要 jq）
make smoke   # 构建并运行 CNI VERSION，无需 root
```

未安装 `jq` 时可单独运行 `make test vet`。`make clean` 只删除 `bin/xnet` 和 `bin/xnetd`，也可继续用 `./build.sh` 构建。运行 `make help` 查看所有目标；有 Docker 时可用 `make image` 构建 `xnet:dev`。部署示例和注意事项见[开发与测试指南](docs/development.md)。

## 代码来源

首版直接移植 [Glue @ `afb7491`](https://github.com/understanding-k8s-network-system/glue/tree/afb7491e311cc7d03697dc4c6d67f1889392ba12)，保留其 [Apache 2.0 许可证](LICENSE)。本次仅适配项目命名、构建和部署配置，并修正静态检查问题；数据面和地址分配逻辑沿用上游。

## 开发文档

- [架构草案](docs/architecture.md)：组件职责、CNI 生命周期与待定设计点。
- [开发路线图](docs/roadmap.md)：分阶段目标和验收标准。
- [开发与测试指南](docs/development.md)：建议的本地开发流程、测试层次和调试检查项。

## 贡献与状态

项目仍在起步阶段，目录结构、API、网络配置格式和数据面实现都可能调整。提交实现时，请同时说明适用场景、限制、测试方式及尚未覆盖的行为；不要将未验证的网络能力或性能数据描述为已支持。
