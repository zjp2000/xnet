# XNet

XNet 是一个面向 Kubernetes 的 CNI 网络插件项目，目标是通过 Linux 原生网络能力构建轻量、可观测、便于扩展的 Pod 网络，并作为持续学习 Kubernetes 网络、CNI 与节点 Agent 开发的工程项目。

> **项目状态：设计与起步阶段。** 当前仓库尚无可运行的 XNet 实现。下文的功能属于目标规划，不代表已经实现或经过性能验证。

## 项目目标

- 以 CNI 标准为入口，为 Pod 配置网络，并正确处理 ADD、DEL、CHECK 等生命周期操作。
- 先支持基于 Linux macvlan、ipvlan 的节点内网络接入，逐步完善地址管理和节点协同。
- 后续探索 ipvlan L3、跨节点通信以及 Kubernetes NetworkPolicy。
- 保持实现简洁、职责清楚，并通过测试和可复现的实验验证网络行为与性能。
- 通过 Node Agent 管理节点侧网络准备与配置；当前不引入 Operator/CRD，优先保持组件精简。

## 设计方向

XNet 计划由以下部分协同工作：

- **CNI 插件**：响应容器运行时的 CNI 调用，在 Pod 网络命名空间内创建和配置网络接口，并负责释放资源。
- **Node Agent**：以 DaemonSet 形式运行在节点上，负责节点网络准备、状态协调和 CNI 安装/配置等工作。

数据面优先评估 macvlan 和 ipvlan。跨节点通信采用 host-gw 路由模式，直接通过底层网络转发，不使用隧道封装；NetworkPolicy 的规则模型和实现机制需要结合 MVP 的数据面验证后再确定。性能是设计目标，结论应以基准测试数据为准。

## 功能规划

| 能力 | XNet 当前状态 | 规划 |
| --- | --- | --- |
| CNI 生命周期与基础测试 | 尚未实现 | MVP 基础 |
| macvlan | 尚未实现 | 初始数据面选项 |
| ipvlan L2 | 尚未实现 | 初始数据面选项 |
| ipvlan L3 | 尚未实现 | 后续阶段 |
| 跨节点 host-gw 路由 | 尚未实现 | 后续实现与验证 |
| NetworkPolicy | 尚未实现 | 后续阶段 |
| Node Agent | 尚未实现 | 随 MVP 明确职责并逐步实现 |

## 参考项目

XNet 的初始实现参考 [Glue](https://github.com/understanding-k8s-network-system/glue)，其代码用于学习 macvlan/ipvlan、CNI 调用、节点配置及 Linux 网络设备操作。Glue 是参考原型，不是 XNet 的代码或功能状态说明；XNet 会以独立、可测试、逐步演进的实现为目标。

## 开发文档

- [架构草案](docs/architecture.md)：组件职责、CNI 生命周期与待定设计点。
- [开发路线图](docs/roadmap.md)：分阶段目标和验收标准。
- [开发与测试指南](docs/development.md)：建议的本地开发流程、测试层次和调试检查项。

## 贡献与状态

项目仍在起步阶段，目录结构、API、网络配置格式和数据面实现都可能调整。提交实现时，请同时说明适用场景、限制、测试方式及尚未覆盖的行为；不要将未验证的网络能力或性能数据描述为已支持。
