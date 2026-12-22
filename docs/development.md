# 开发与测试指南

## 环境与构建

使用 Linux、`go.mod` 声明的 Go 版本（或兼容版本）、GNU Make、Bash。非特权检查需要 jq、ShellCheck、Python 3 及 PyYAML；Chart 检查另需 Helm 3（CI 使用 3.17.4）。编译和测试不需要 Docker 或当前 kubeconfig，镜像任务才使用 Docker。

```bash
make clean
make build                       # 默认目标；生成 bin/xnet 和 bin/xnetd
make check                       # 格式、脚本、Unit、vet、CNI VERSION
make test-race                    # 独立，不纳入 make check
make check-helm                  # 离线 Helm lint、结构校验和 schema 负向用例
make help
```

用 `make fmt` 格式化 Go 源码。可覆盖 `GO`、`BIN_DIR`、`GO_BUILD_FLAGS`；`clean` 只删除目标二进制。`make smoke` 检查 CNI VERSION 的 `supportedVersions`，不创建网络。CI 只跑非特权的 Check、Race 和 Helm，不部署集群或发布镜像。

| 测试类型 | 运行环境 | 验证目标 |
| --- | --- | --- |
| Unit | 普通环境，`go test ./...` | 参数、CIDR、路由规划、配置/缓存、策略编译与更新等 Go 逻辑 |
| Integration | Linux Root + 独立 netns | 真实内核 IPvLAN、CNI 与防火墙；可控的模拟 API 与 Service DNAT |
| E2E | 专用 kubeadm 集群 | 真实 kubelet、CRI、Kubernetes API、kube-proxy 与 XNet 集成 |

## Integration：独立网络命名空间

专用 Linux VM 需已加载或可加载 IPvLAN L3S、conntrack、NAT、nftables，具有创建 netns 和 veth/bridge 的权限。依赖 `ip`、`tc`、`ping`、`iptables`、`nft`、`jq`、`timeout`、Python 3，以及标准 `ipvlan`、`host-local` 二进制。默认从 `/opt/cni/bin` 查找插件。

```bash
make test-agent
make test-datapath
make test-hooks
make test-policy
make -j test-integration CNI_PATH=/path/to/cni-plugins
```

四组按顺序运行，即使开启 Make 并行。Make 用当前用户构建，仅脚本创建网络时使用 sudo；不把完整用户环境交给 sudo。已构建时也可以直接 `sudo env CNI_PATH=/path/to/cni-plugins ./test/integration/policy.sh`，自定义构建路径时额外设置 `XNET_BIN_DIR`。

```mermaid
flowchart LR
    A1[Pod A1] --- A[Node A netns / xnetd]
    A2[Pod A2] --- A
    B1[Pod B1] --- B[Node B netns / xnetd]
    A --- E["独立 underlay bridge / 外部端点"]
    B --- E
    E --- API[Python API fixture]
```

- **Agent**：Standalone 启停、显式/自动发现父接口、地址与 NAT、重复启动、非法配置与无关资源保护。
- **Datapath**：真实委托 ADD/DEL、同/跨节点、外部观测 SNAT、模拟 Service、Node Watch 变更、Agent 异常退出恢复、netns 消失和并发分配。
- **Hooks**：按路径测新 TCP 连接，阻断后必须有 nftables 命中计数、撤规则后必须恢复。
- **Policy**：检查 Kubernetes 默认开启及显式启用、两侧策略、标签与 Spec、首包、规则漂移、非法 Pod、IP 复用、API 间歇中断和 Agent 恢复。

API fixture 使用独立临时 JSON 状态模拟 List/Watch 对象，不替换内核数据面。每组只清理自己的 PID、netns、临时目录和测试网络名对应的 IPAM。失败先写诊断到 `artifacts/integration/<timestamp>-<run-id>/<suite>/`，再执行清理。若清理失败，按输出的具体名称检查残留；不要清空宿主机路由表、nftables ruleset 或共享 CNI 目录。

## Kubernetes E2E

须显式提供 **专用测试** `K8S_CONTEXT`，且集群已经通过当前 Chart 部署 XNet、开启策略。需要两个 Ready 的可调度 Linux Worker、kubeadm、kube-proxy iptables 模式及 [Host-GW 前提](../README.md#部署前)。运行账户需能读取节点、kube-proxy 配置与 Agent 状态/日志、执行测试 Pod 探测并管理测试 Namespace 中的资源。Connectivity 需要允许在测试 Namespace 内创建一个临时 `hostNetwork` 探针，除此之外不需要宿主机挂载或特权 Pod。

```bash
make test-e2e K8S_CONTEXT=xnet-test
make test-e2e K8S_CONTEXT=xnet-test SUITE=connectivity
make test-e2e K8S_CONTEXT=xnet-test SUITE=service
make test-e2e K8S_CONTEXT=xnet-test SUITE=policy
make test-e2e K8S_CONTEXT=xnet-test SUITE=lifecycle ALLOW_DISRUPTIVE=1
```

| 套件 | 主要验证 |
| --- | --- |
| `connectivity` | NodeCIDR 归属、双向同/跨节点、DNS、本机 `xnet` 路径、Pod 重建；外部 SNAT 可选 |
| `service` | ClusterIP 同/跨节点、本地回流、端口映射、DNS、混合后端和 EndpointSlice 增删 |
| `policy` | 真实 NetworkPolicy API、两方向隔离、跨 Namespace/选择器/端口、ClusterIP、规则的更新/删除、容器启动阶段与身份更换 |
| `lifecycle` | Pod 重新调度、逐个重启选中 Worker 的 Agent、已有策略和网络恢复、新 Pod 接入；具有干扰性 |

默认只跑前三组。测试创建专用 Namespace 与带运行标签的资源；不创建或销毁集群，也不改变 CNI 安装。故障诊断写至 `artifacts/e2e/<timestamp>-<run-id>/`，收集测试对象、日志和事件以及选中节点的 Agent 状态（Pod 的环境变量字段和 annotations 不写入诊断），不采集 Secret、kubeconfig 或令牌；随后删除本次测试 Namespace。

测试镜像可用 `E2E_SERVER_IMAGE`、`E2E_CLIENT_IMAGE` 覆盖（服务端需要 BusyBox `httpd`、`wget`、`nslookup`；客户端需要 shell 和 curl）。默认分别为 BusyBox `1.37.0` 和 curl `8.12.1`。设置 `E2E_EXTERNAL_URL=http://<测试主机>/<路径>` 时，目标应在 HTTP 正文返回接收到的连接源 IPv4；默认与 Worker A 的节点 IP 比较，父接口地址不同时传 `E2E_SNAT_IP`。未配置会明确跳过外部子用例，不访问公共互联网。

E2E 的首包测试从容器入口开始记录每次新 TCP 请求，不能观察 CNI ADD 内部窗口；对 IP 复用的确定性验证由 Integration 提供。未指定专用集群时不执行 E2E；不要把静态检查当作集群验收。

## 镜像、部署与配置参数

```bash
make image IMAGE=registry.example.com/xnet:dev
make push  IMAGE=registry.example.com/xnet:dev
make deploy K8S_CONTEXT=xnet-test IMAGE=registry.example.com/xnet:dev MASTER_INTERFACE=ens192
make uninstall K8S_CONTEXT=xnet-test    # 先按安全停用步骤处理 Pod 并确认 DEL
```

构建、推送、安装各自独立。构建默认 `IMAGE_REPO=xnet`、`IMAGE_TAG` 为 Git 短提交号（无 Git 时为 `dev`）；推送与部署均需显式给出 `IMAGE`。构建使用多阶段 Dockerfile；最终镜像仅包含二进制和运行时需要的依赖、证书。请选用可被所有节点拉取的独立镜像标签。

| 部署变量 | 默认值 / 说明 |
| --- | --- |
| `K8S_CONTEXT` | 必填；校验存在，不切换 kubeconfig 当前 Context |
| `HELM_RELEASE`、`NAMESPACE` | `xnet`、`kube-system`；Chart 资源名固定，每集群一套 |
| `MASTER_INTERFACE` | `eth0`；各节点应使用相同的父接口名 |
| `NETWORK_POLICY` | `true`；基础部署可显式设 `false`；拒绝原地切换现有 Release 的模式 |
| `HELM_TIMEOUT` | `5m`；安装后另等待 DaemonSet rollout |

只在实验环境直接运行 `xnetd`。`-master-interface` 留空时自动查找 IPv4 默认路由的接口；`-subnet-file` 默认 `/run/xnet/subnet.json`；`-kubeconfig-file` 可用于显式 Kubernetes API 配置。Standalone 必须明确给出 `-pod-cidr`、`-node-cidr`、`-service-cidr`，不开策略，不协调远端路由。

更多排障和操作边界：[状态与生命周期](architecture.md)、[数据面排障](datapath.md#排障命令与限制)、[策略停用](network-policy.md#安全停用步骤)。
