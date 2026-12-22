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
| E2E | Linux + Docker + kind（独立集群） | 真实 kubelet、CRI、Kubernetes API、kube-proxy 与 XNet 集成 |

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

API fixture 使用独立临时 JSON 状态模拟 List/Watch 对象，不替换内核数据面。每组只清理自己的 PID、netns、临时目录和测试网络名对应的 IPAM。若清理失败，按输出的具体名称检查残留；不要清空宿主机路由表、nftables ruleset 或共享 CNI 目录。

## Kubernetes E2E

在 Linux 上准备可由当前用户访问的 Docker daemon、kind、kubectl、Helm 3、jq、curl、Python 3、GNU Make 和常用 coreutils（含 `timeout`、`sha256sum`）及 tar。需要镜像源和缺失 CNI 插件下载地址可访问、足够的 CPU、内存和磁盘空间；`artifacts/e2e/` 需可写。宿主机内核需支持 IPvLAN L3S、netns、nftables、conntrack 和 iptables NAT，脚本在 kind 节点内做功能探测，不主动修改宿主机 sysctl、防火墙或加载模块。

验证环境：Debian Linux `6.1.0-40-amd64`、Docker `28.5.1`、kind `v0.32.0`、Kubernetes `v1.35.8`（`kindest/node:v1.35.8`）、Helm `v3.19.0`。节点自带的 host-local、portmap 支持 CNI 1.0.0；缺失的 ipvlan 使用官方 CNI plugins `v1.8.0`（固定 SHA256；amd64/arm64）。

```bash
make test-e2e
make test-e2e SUITE=connectivity
make test-e2e SUITE=service
make test-e2e SUITE=policy
make test-e2e SUITE=lifecycle
make test-e2e KEEP_CLUSTER=1
make test-e2e KIND_NODE_IMAGE=kindest/node:v1.35.8
```

每次构建当前工作区的独立镜像，创建一主两从 kind 集群（IPv4、iptables kube-proxy、无 kindnet），自动准备标准 CNI 插件，仅通过现有 Helm Chart 部署 XNet，开启策略。PodCIDR/ServiceCIDR 不得与 kind Docker bridge 子网重叠；不需要的 local-path-provisioner 从该测试集群移除。CoreDNS 使用自身已有的安全上下文，不放宽策略校验。

| 套件 | 主要验证 |
| --- | --- |
| `connectivity` | NodeCIDR 归属、双向同/跨节点、DNS、本机 `xnet` 路径、Pod 重建；两个 Worker 的节点出口 SNAT |
| `service` | ClusterIP 同/跨节点、本地回流、端口映射、DNS、混合后端和 EndpointSlice 增删 |
| `policy` | 真实 NetworkPolicy API、两方向隔离、跨 Namespace/选择器/端口、ClusterIP、规则的更新/删除、Init Container/主容器启动阶段与身份更换 |
| `lifecycle` | Pod 重新调度、逐个重启 Worker 的 Agent、已有策略和网络恢复、新 Pod 接入 |

默认 `SUITE=all`，最后执行 lifecycle。测试使用独立集群、临时 kubeconfig、唯一名称及镜像标签，不切换用户当前 Context。测试镜像可用 `E2E_SERVER_IMAGE`、`E2E_CLIENT_IMAGE` 覆盖（默认 BusyBox `1.37.0`、curl `8.12.1`；服务端需要 BusyBox httpd/CGI、wget、nslookup）。SNAT 从 Pod 请求位于 kind Docker bridge 的临时 HTTP CGI 回显容器，校验实际 TCP 对端为对应 Worker 的 eth0 IPv4；不访问公网，也不发布宿主机端口。

E2E 失败诊断包括资源状态、事件、Agent 日志（含主动重启前日志）、测试节点网络和 Pod netns 信息。不归档 kubeconfig、Secret、令牌、完整 Pod annotations 或环境变量。默认删除本次节点容器及匿名卷、回显容器、XNet 唯一镜像标签和临时目录；共享 kind bridge 和公共镜像缓存保留，不全局清理 Docker。

`KEEP_CLUSTER=1` 保留已创建的集群和本次运行资源（成功或失败），包括仅当前用户可读的临时 kubeconfig。使用日志输出的 `export KUBECONFIG=...` 和 `kubectl get pods -A` 等命令排查；结束后按日志中精确的 `kind delete cluster --name ... --kubeconfig ...`、`docker rm`（如有回显容器）、`docker image rm`、`rm -rf` 命令清理。

E2E 首包测试从容器入口开始，不观察 CNI ADD 内部窗口；Agent 重启期间的连接抽样不能证明绝无策略失效窗口。IP 复用的确定性验证由 Integration 提供。kind 验证真实 Kubernetes/Linux 数据路径，不替代多 VM 的物理 underlay、NodePort/HostPort、生产负载和性能测试；静态检查不等同于集群验收。

## 测试产物与清理

- **Integration**：成功不创建诊断目录。测试失败或收到 SIGINT、SIGTERM、SIGHUP 时，先采集诊断再清理资源；仅资源清理失败时，保存清理错误及仍能获取的信息。诊断位于 `artifacts/integration/<timestamp>-<run-id>/<suite>/`。通过 sudo 启动时，本次诊断交给发起 sudo 的用户；直接以 root 运行时不推断其他用户。
- **Kind E2E**：实时日志写入 `artifacts/e2e/<timestamp>-<run-id>/run.log`。成功时只删除本次运行目录；测试失败、收到上述信号或清理失败时，保留可用日志和失败摘要。测试本身失败时在销毁集群前采集诊断。日志写入失败也会使测试返回失败。`KEEP_CLUSTER=1` 只保留测试环境，不改变产物策略。

`make clean` 只清理编译产物。`make clean-artifacts` 删除仓库下的整个 `artifacts/`，包括所有历史诊断，不清理测试资源、不自动提权。**不要在任何测试仍在运行时执行 `make clean-artifacts`。**

无需特权即可运行 `bash hack/test-artifact-lifecycle.sh`，验证成功、失败及清理错误的产物保留逻辑。SIGKILL、系统崩溃或断电可能导致退出清理未执行，留下测试产物或测试资源，需要手动检查。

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
