# 开发与测试指南

## 开发环境

使用 `go.mod` 声明的 Go 版本（或兼容版本）、GNU Make、Bash。构建和 Go 单元测试只需 Go 及模块依赖，不需要 Docker 或 kubeconfig；网络测试的额外依赖见对应章节。

| 变量 | 默认值 | 用途 |
| --- | --- | --- |
| `GO` | `go` | Go 命令 |
| `BIN_DIR` | `bin` | 本地二进制输出目录 |
| `GO_BUILD_FLAGS` | `-trimpath -mod=readonly` | Go 构建参数 |
| `RACE` | `0` | `make check` 执行普通测试（`0`）或 Race（`1`） |
| `SUITE` | `all` | Integration 或 E2E 的套件 |
| `CNI_PATH` | `/opt/cni/bin` | Integration 委托插件搜索路径（可用 `:` 分隔） |
| `XNET_BIN_DIR` | 仓库下的 `bin/` | 直接运行 Integration 脚本时指定二进制目录；Make 自动传入 `BIN_DIR` 的绝对路径 |
| `KIND` | `kind` | E2E 使用的 kind 命令 |
| `KIND_NODE_IMAGE` | `kindest/node:v1.35.8` | kind 节点镜像；覆盖时也必须支持原生 nftables kube-proxy |
| `KEEP_CLUSTER` | `0` | E2E 是否保留测试集群（`0` 或 `1`） |
| `E2E_SERVER_IMAGE` | `docker.io/library/busybox:1.37.0` | E2E 服务端镜像，需提供 BusyBox httpd/CGI、wget 和 nslookup |
| `E2E_CLIENT_IMAGE` | `docker.io/curlimages/curl:8.12.1` | E2E HTTP 客户端镜像 |

## 构建与清理

```bash
make help
make build                   # 默认目标；生成 bin/xnet 和 bin/xnetd
make build BIN_DIR=bin/custom
make clean BIN_DIR=bin/custom
make clean                   # 只删 bin/xnet 和 bin/xnetd
```

镜像使用 Docker BuildKit 的 `TARGETARCH`，支持 Linux amd64 和 arm64。构建时下载官方 CNI plugins `v1.8.0` 发布包，用 Dockerfile 中按架构固定的 SHA256 校验；最终镜像内置 `nft`、CA 证书和标准 `ipvlan`、`host-local` 及其上游许可证。Agent 启动时不联网下载插件。

| 环境 | 标准插件来源 |
| --- | --- |
| Kubernetes Helm 部署 | 镜像内置，由 Agent 校验并补装缺失插件 |
| kind E2E | 同 Helm 部署；测试验证缺失时补装、已有插件保持不变 |
| 本地 Integration | 测试环境自行提供，按 `CNI_PATH` 查找，不修改系统 CNI 安装目录 |

## 非特权检查

```bash
make fmt                     # 用 gofmt 格式化 Go 源码
make vet
make check
make check RACE=1
```

`make check` 额外需要 gofmt、ShellCheck、jq、Python 3 与 PyYAML、Helm 3。它检查 Go 格式、Shell/Python/JSON/YAML、产物生命周期和离线 Helm 渲染与 Schema，执行 `go vet`、一轮 Go 测试，并构建二进制检查 CNI `VERSION` 响应。它不安装依赖、不提权、不创建 netns，也不调用 Docker、kind 或访问 Kubernetes。`RACE=1` 用 Race 替代普通测试，不执行两轮。

## Go 单元测试

```bash
make test
make test-race
```

单测覆盖 CNI 插件兼容性、安装与清理、配置合法性与默认值、CIDR 与地址计算、路由规划、NAT 规则与命令错误传播、缓存和状态转换，以及本地 Endpoint 方向绑定、组合共享与回收、选择器、IPBlock、端口范围与 NamedPort。策略测试还检查 verdict 替换与引用删除顺序、纯成员更新、无变化零写入、失败重试与审计；不依赖 root、真实网卡或集群。Race 需要受支持的 Go 平台、CGO 和可用的 C 编译器。

策略对象计数和分阶段 benchmark（编译、Host + 代表性 Pod 渲染、相同输入的脚本差分）：

```bash
go test ./internal/policy -run '^TestScalePolicyCounts$' -v
go test ./internal/policy -run '^$' -bench 'Benchmark.*Policy' -benchmem -count=3
```

数据分布及新旧实测见[规模对照](network-policy.md#规模对照)。

### Host-GW 基准

```bash
go test ./internal/agent ./internal/datapath -run '^$' -bench 'NodeRoute|HostGW|SyncRoutes' -benchmem -count=5
```

`NodeRouteSnapshot` 测真实 NodeLister 到 `syncRoutes` 注入点；旧版这段包含 CIDR 校验，新版将校验移到 `HostGWPlan/build`。后者及规划各场景单独计时，覆盖 100、1000、5000 个远端节点；`many-foreign` 另有 10,000 条无关路由。前后均不含 LinkByName、Netlink 读写及替换前的内核复查，不能据此推算集群吞吐或收敛延时。

Linux 6.1、amd64 Xeon E5-2673 v3、Go 1.27.4，同一命令各 5 次的中位数（`ns/op · B/op · allocs/op`）：

| 阶段 | 远端节点 | 改造前 | 改造后 |
| --- | ---: | ---: | ---: |
| Lister → 注入点 | 100 | 152490 · 24504 · 525 | 17608 · 11704 · 110 |
| Lister → 注入点 | 1000 | 11112534 · 222361 · 5031 | 163092 · 107256 · 1013 |
| Lister → 注入点 | 5000 | 247205305 · 1391515 · 25041 | 839949 · 603385 · 5018 |
| 构建 | 5000 | 2249612 · 2490185 · 20013 | 1695178 · 1130193 · 20010 |
| 初始规划 | 5000 | 5684027 · 9831497 · 25032 | 472839 · 1751936 · 33 |
| 稳态规划 | 5000 | 3355818 · 2167773 · 30015 | 1335234 · 590144 · 17 |
| 下一跳更新规划 | 5000 | 3522752 · 2168541 · 30017 | 1323912 · 590224 · 18 |
| 单节点删除规划 | 5000 | 3352468 · 2167757 · 30011 | 1340251 · 590152 · 18 |
| 无关路由规划（额外 10000 条） | 5000 | 10928979 · 2687774 · 160015 | 2672402 · 590144 · 17 |

1000 → 5000 节点时，到注入点的耗时由约 22 倍增长变为约 5 倍；新版校验成本不在该行，应同时看构建阶段。下一跳场景的预期计划也由一次删除加一次新增变为一次替换。

## Integration：独立网络命名空间

使用专用 Linux VM，需支持 IPvLAN L3S、conntrack、原生 nftables IPv4 NAT/filter，并有创建 netns 和 veth/bridge 的权限。依赖 `ip`、`tc`、`ping`、`nft`、`jq`、`timeout`、Python 3，以及标准 `ipvlan`、`host-local` 二进制。默认从 `/opt/cni/bin` 查找插件；不在系统路径时，使用 `CNI_PATH=/path/to/plugins make test-integration`。

```bash
make test-integration
make test-integration SUITE=agent
make test-integration SUITE=datapath
make test-integration SUITE=hooks
make test-integration SUITE=policy
```

默认按 `agent → datapath → hooks → policy` 串行运行；`make -j` 不改变顺序。Make 用当前用户构建；仅各套件以 root 运行，普通用户由入口调用 sudo，只显式透传 `CNI_PATH` 和 `XNET_BIN_DIR`。已构建时可直接执行 `SUITE=policy ./test/integration/run.sh`。

```mermaid
flowchart LR
    A1[Pod A1] --- A[Node A netns / xnetd]
    A2[Pod A2] --- A
    B1[Pod B1] --- B[Node B netns / xnetd]
    A --- E["独立 underlay bridge / 外部端点"]
    B --- E
    E --- API[Python API fixture]
```

| 套件 | 主要验证 |
| --- | --- |
| `agent` | 通过 Kubernetes API fixture 启停、显式父接口和 IPv4 默认路由发现、地址和 NAT、外部表/路由/设备保护、TERM 保留并接管、启动校验/冲突零写入、真实下一跳替换、幂等显式清理以及 NAT 原子性 |
| `datapath` | IPvLAN L3S、有效 CNI CHECK 和删除/恢复 Pod 直连默认路由后的 CHECK 失败与恢复、Node 路由收敛和手动删路由后的周期修复；真实 TCP 验证直连、出站 SNAT、本地和远端 Service、LOCAL 源及 DNAT 到外部地址的排除条件；SIGKILL 路由保留和接管、CNI/IPAM 生命周期 |
| `hooks` | Netfilter 挂点与绕过路径、TCP DNAT、Hairpin SNAT、nftables 命中计数 |
| `policy` | 策略开启时的 CNI CHECK 与 Endpoint 登记校验、出口和回流 SNAT、双方向同/跨节点直连及本地/远端 Service 策略、verdict 替换与组回收、成员增量更新和漂移修复、源地址防伪与未批准 Endpoint、CNI ADD 后首条受控流量、Ready 写入失败重试、IP 复用与延迟 DEL、API 断线和 Agent 停机保护 |

API fixture 提供 `kubeadm-config` 和基于独立临时 JSON 状态的 Kubernetes List/Watch；Agent 使用独立 kubeconfig 与 `NODE_NAME`，并设置 `XNET_INSTALL_CNI=false`。基础套件显式关闭策略。模拟 Service DNAT 只装在源节点 netns 的 `ip xnet_test_service` OUTPUT NAT 基链（`dstnat`，即 `-100`）；不使用真实 kube-proxy。失败时保存各测试 netns 的 `nft -a list ruleset`、地址、路由及日志。每组只清理自己的 PID、netns、临时目录和测试网络名对应的 IPAM；不要清空宿主机 ruleset、路由表或共享 CNI 目录。

## kind E2E

在 Linux 上准备可由当前用户访问的 Docker daemon（启用 BuildKit）、kind、kubectl、Helm 3、jq、Python 3、GNU Make 和常用 coreutils（含 `timeout`）。构建镜像需要访问镜像源及官方 CNI 发布包；测试还需足够的 CPU、内存和磁盘空间，且 `artifacts/e2e/` 可写。需要 Linux 5.13+，并支持 IPvLAN L3S、netns、conntrack 和原生 nftables IPv4 NAT/filter。节点镜像须提供 `nft`、`ip`、`conntrack`；脚本在各测试节点的私有 netns 中探测，不主动修改宿主机 sysctl、防火墙或加载模块。

使用支持 `kubeProxyMode: nftables` 的 kind。默认 Kubernetes `v1.35.8`（`kindest/node:v1.35.8`）；不支持该模式的镜像会报错，不会回退。

```bash
make test-e2e
make test-e2e SUITE=connectivity
make test-e2e SUITE=service
make test-e2e SUITE=policy
make test-e2e SUITE=lifecycle
make test-e2e KEEP_CLUSTER=1
make test-e2e KIND_NODE_IMAGE=kindest/node:v1.35.8
```

每次构建当前工作区的独立镜像，创建一主两从 kind 集群（IPv4、原生 nftables kube-proxy、无 kindnet），仅通过现有 Helm Chart 部署 XNet，开启策略。测试核对 ConfigMap 中的代理模式、三个 kube-proxy Ready，并在每个节点检查 `ip kube-proxy`、`ip xnet_nat` 和 `inet xnet_policy`。Helm 不配置 kube-proxy。部署前只在本次创建的一个 worker 容器内移除委托插件；部署后检查所有节点的插件与配置，核对其他节点预装插件未被覆盖。PodCIDR/ServiceCIDR 不得与 kind Docker bridge 子网重叠；不需要的 local-path-provisioner 从该测试集群移除。CoreDNS 使用自身已有的安全上下文，不放宽策略校验。

| 套件 | 主要验证 |
| --- | --- |
| `connectivity` | NodeCIDR 归属、双向同/跨节点、DNS、本机 `xnet` 路径、Pod 重建；两个 Worker 的节点出口 SNAT |
| `service` | 真实 ClusterIP 同/跨节点、Service port/targetPort 转发、混合后端和 EndpointSlice 增删；通过对端地址和计数区分 XNet 的不同 Pod 回流与 kube-proxy 的 Pod 自访 SNAT |
| `policy` | 真实 NetworkPolicy API、Ingress/Egress 独立限制、Pod/Namespace 标签变化、IPBlock/except、NamedPort、端口范围和策略并集；验证直连及 ClusterIP 的 DNAT 后匹配、Pod 启动隔离和策略删除恢复 |
| `lifecycle` | Pod 重新调度、手动删路由的周期修复、Worker Agent 重启时监听目标路由并验证策略与允许流量、NAT 无重复、Service 恢复、新 Pod 接入；确认 DEL 后 Helm 卸载保留路由，再在各 kind 节点命名空间重复执行显式清理 |

默认按 `connectivity → service → policy → lifecycle` 串行运行，只创建一次集群。独立 kubeconfig、唯一集群名称和镜像标签与普通部署无关，不使用 `K8S_CONTEXT` 或 `IMAGE`。SNAT 测试从 Pod 请求 kind Docker bridge 上的临时 HTTP CGI 回显容器，校验实际 TCP 对端是对应 Worker 的 eth0 IPv4，不访问公网、不发布宿主机端口。

`[TIME]` 记录各阶段和策略探测组（`local` / `remote` 为预期结果）的秒级耗时；策略组只并行同一策略状态的四条路径，每条阻断路径仍连续验证四次。失败时另列诊断耗时，最后在终端输出清理和总耗时。比较性能时先预热，在同一宿主机、相同镜像配置下用 `time make test-e2e` 串行运行至少三次并取中位数；若要保留成功日志，将终端输出保存到仓库外（用 `tee` 时启用 `pipefail`）。

E2E 失败诊断包括资源状态、事件、Agent 日志（含主动重启前日志）、kube-proxy 模式和各节点代理日志、节点 `nft -a list ruleset` 和相关表，以及 Pod netns 的规则与路由。不归档 kubeconfig、Secret、令牌、完整 Pod annotations 或环境变量。默认删除本次节点容器及匿名卷、回显容器、XNet 唯一镜像标签和临时目录；共享 kind bridge 和公共镜像缓存保留，不全局清理 Docker。

`KEEP_CLUSTER=1` 保留已创建的集群和本次运行资源（成功或失败），包括仅当前用户可读的临时 kubeconfig。若 lifecycle 已正常完成，留下的集群中 XNet 已卸载。使用日志输出的 `export KUBECONFIG=...` 和 `kubectl get pods -A` 等命令排查；结束后按日志中精确的 `kind delete cluster --name ... --kubeconfig ...`、`docker rm`（如有回显容器）、`docker image rm`、`rm -rf` 命令清理。

原生 NAT 已在 Linux 6.1 / nft 1.0.6 的独立 netns、以及 kind 0.32.0 / Kubernetes 1.35.8 的三节点集群中实测。集成测试覆盖启用与关闭策略；kind 覆盖启用策略时的真实 Service、两个 Worker 的出口源地址和卸载后的表归属。

E2E 首包测试从容器入口开始，不观察 CNI ADD 内部窗口；Agent 重启期间的连接抽样不能证明绝无策略失效窗口。IP 复用的确定性验证由 Integration 提供。kind 验证真实 Kubernetes/Linux 与原生 nftables 代理路径；不验证其他代理模式，不替代多 VM 的物理 underlay、NodePort、生产负载和性能测试。表存在或静态检查都不等同于 Service 流量验收。

## 测试产物与清理

- **Integration**：成功不创建诊断目录。测试失败或收到 SIGINT、SIGTERM、SIGHUP 时，先采集诊断再清理资源；仅资源清理失败时，保存清理错误及仍能获取的信息。诊断位于 `artifacts/integration/<timestamp>-<run-id>/<suite>/`。通过 sudo 启动时，本次诊断交给发起 sudo 的用户；直接以 root 运行时不推断其他用户。
- **Kind E2E**：实时日志写入 `artifacts/e2e/<timestamp>-<run-id>/run.log`。成功时只删除本次运行目录；测试失败、收到上述信号或清理失败时，保留可用日志和失败摘要。测试本身失败时在销毁集群前采集诊断。日志写入失败也会使测试返回失败。`KEEP_CLUSTER=1` 只保留测试环境，不改变产物策略。

显式执行 `make clean-artifacts` 会删除仓库下的整个 `artifacts/`，包括所有历史诊断，不清理测试资源、不自动提权。它与 `make clean` 独立。**不要在任何测试仍在运行时执行 `make clean-artifacts`。**

`make check` 包含生命周期模拟检查，也可单独运行 `bash hack/test-artifact-lifecycle.sh`。SIGKILL、系统崩溃或断电可能使退出清理无法执行，需要手动检查。

## CI

GitHub Actions 在 Ubuntu 24.04 上安装固定版本的 Helm 及 jq、ShellCheck、PyYAML，从 `go.mod` 获取 Go 版本。push 和 pull request 只运行 `make check RACE=1`；不执行 Integration 或 E2E，不推送镜像、不部署。

## 常见问题

- **Integration 失败**：检查输出的产物目录和测试日志，确认 root 权限、内核能力及 `CNI_PATH`。若清理失败，核对并终止残留测试进程，再用 `sudo ip netns del <测试 netns>` 删除对应命名空间；只清理输出中确认属于本次运行的临时目录和 `/var/lib/cni/networks/` 下的测试目录。
- **E2E 失败**：从输出路径下的 `summary.txt` 查看失败阶段及退出码，再查看 `run.log`、节点网络和 Agent 日志。若环境已保留或资源清理失败，按输出的本次资源名检查，勿清理无关集群、镜像和容器。

## 镜像与部署参数

构建和部署命令见 [README 快速部署](../README.md#快速部署)。默认 `IMAGE_REPO=xnet`、`IMAGE_TAG` 为 Git 短提交号（无 Git 时为 `dev`），只可用于构建；推送与部署均需显式给出 `IMAGE`。`make uninstall K8S_CONTEXT=xnet-test` 只完成 Helm 阶段；按[安全停用步骤](network-policy.md#安全停用步骤)先完成 Pod 的 CNI DEL，再于 Helm 卸载后逐节点显式清理路由与策略表。

| 部署变量 | 默认值 / 说明 |
| --- | --- |
| `K8S_CONTEXT` | 必填；校验存在，不切换 kubeconfig 当前 Context |
| `HELM_RELEASE`、`NAMESPACE` | `xnet`、`kube-system`；Chart 资源名固定，每集群一套 |
| `MASTER_INTERFACE` | `eth0`；各节点应使用相同的父接口名 |
| `NETWORK_POLICY` | `true`；基础部署可显式设 `false`；拒绝原地切换现有 Release 的模式 |
| `HELM_TIMEOUT` | `5m`；安装后另等待 DaemonSet rollout |

只在实验环境直接运行 `xnetd`。`-master-interface` 留空时自动查找 IPv4 默认路由的接口；`-subnet-file` 默认 `/run/xnet/subnet.json`；`-kubeconfig-file` 可用于显式 Kubernetes API 配置。Agent 总是从 Kubernetes 获取 CIDR；通过 `-network-policy=false` 可关闭策略，但仍需 `nft`。直接运行默认不安装 CNI；只有显式设置 `XNET_INSTALL_CNI=true` 才启用，Helm 已设置，Integration 明确关闭。

更多排障和操作边界：[状态与生命周期](architecture.md)、[数据面排障](datapath.md#排障命令与限制)、[策略停用](network-policy.md#安全停用步骤)。
