# XNet 开发与测试指南

以下构建命令无需 root。真实网络测试仅在可回滚的虚拟机或测试集群执行。

## 构建与部署示例

```bash
make build                   # 生成 bin/xnet 和 bin/xnetd
make smoke                   # 构建并运行 CNI VERSION，无需 root
make test                    # 检查 macvlan / ipvlan 的 host-local 委托配置
make check-scripts           # 只检查 Shell 和 JSON 配置语法，需要 jq
```

如需在测试集群验证 DaemonSet，请先确认所选清单的 `-stick-cni-master` 是测试节点的实际父接口，再从仓库根目录运行（需要 Docker 和 `kubectl`，无需先在宿主机编译）：

```bash
make k8s-deploy K8S_CONTEXT=xnet-test
make k8s-deploy K8S_CONTEXT=xnet-test K8S_MANIFEST=script/kube-deploy/xnet-macvlan.yaml
```

- 目标依次构建、推送镜像，再用同一镜像更新清单并执行 `kubectl apply`，不会改写源 YAML。默认使用 [ipvlan L2 清单](../script/kube-deploy/xnet-ipvlan.yaml)；上面的第二条命令改用 [macvlan 清单](../script/kube-deploy/xnet-macvlan.yaml)，两条任选其一。省略 `K8S_CONTEXT` 时使用 `kubectl` 当前上下文，执行前请确认它指向测试集群。
- 默认镜像为 `192.168.20.1/xnet:<Git 短提交号>`，未提交的改动不会改变标签。可用 `IMAGE` 指定完整镜像名；不要复用旧标签，以免节点在 `IfNotPresent` 策略下继续使用缓存的旧镜像。若只构建和推送、不部署，运行 `make image && make push`，覆盖 `IMAGE` 时两次使用同一个值。
- 按测试节点的架构构建，并确保所有节点都能从镜像仓库拉取镜像。如果仓库仅提供 HTTP，需在构建机的 Docker 和各节点的容器运行时中允许访问该 HTTP 仓库。
- 清单沿用 kubeadm 和 iptables 模式 kube-proxy 的环境假设（需要 `kube-system/kubeadm-config`、节点 Pod CIDR 和 `KUBE-MARK-MASQ` 链，镜像中的 iptables 后端必须与节点一致）。Agent 按主机名匹配节点，只监听本节点；watch 正常关闭后重新读取节点并恢复监听，不可恢复的错误则退出，由 DaemonSet 重启。
- 测试节点的 `/opt/cni/bin` 需已有对应的 `macvlan` 或 `ipvlan` 插件，以及 `host-local`、`portmap`。Agent 会向宿主机写入 CNI 二进制和配置，并修改 IPv4 转发、网卡与 iptables/tc 规则，不要与现有 CNI 混用。

Agent 先校验 IPv4 CIDR，数据面配置成功后才原子发布 `subnet.json`。变更 CIDR 时会撤下旧配置，在重建期间 CNI `ADD` 可能暂时失败。

macvlan bridge 和 ipvlan L2 均为经 CNI 父接口出站的本节点 Pod 流量提供 IPv4 SNAT（`MASQUERADE`），集群外目标看到的是节点的出口地址。目的为 Pod 网段或原始目的为 Service 网段的流量不匹配这条规则。若实际出口不是 CNI 父接口，需另行配置出口 SNAT 或回程路由。

ipvlan L2 的默认网关是虚拟下一跳：CNI 在 Pod 中写入静态邻居，节点通过 `tc flower` 按目的 MAC 将流量导入 `xnet`，再走宿主机路由。节点内核需支持 `cls_flower`。升级后需重建缺少默认网关静态邻居的已有 Pod。

当前 `CHECK` 不检查网络状态；`DEL` 委托失败时也可能删除缓存，ipvlan 邻居设置失败不会返回给运行时。真实集群里的故障回滚、重启恢复和 Pod 连通性待验收。Agent 的启动或退出可能重建或清理节点网络资源，勿在生产节点试跑。

## 单机 xnetd 测试脚本

在可回滚的 **Linux 测试虚拟机**中，安装 `iproute2`（`ip` 和 `tc`）、`iptables`、`jq` 后运行：

```bash
make test-xnetd
```

目标先构建二进制，非 root 用户只在运行脚本时用 `sudo`。已有二进制时，可直接执行 `sudo ./script/test/xnetd-smoke.sh`。

脚本在独立网络命名空间里使用临时 veth、显式 IPv4 CIDR 和占位 `KUBE-MARK-MASQ` 链，依次验证 macvlan bridge、macvlan VEPA、ipvlan L2 及 ipvlan L2 再次启动。它检查 `subnet.json`、`xnet` 接口、iptables/tc 规则和 `SIGTERM` 后的清理，失败时输出可用的 Agent 日志。不需要 Kubernetes 或 CNI 插件，不写本机 CNI 目录；不验证真实 Pod/Service 连通性或 Kubernetes watch。`make check` 不执行该测试。

## 单机 CNI 测试脚本

[`script/test/`](../script/test/) 用来在不启动 Agent 的情况下手动验证 CNI。**仅在可回滚的 Linux 测试机运行**。先执行 `make build`，准备 `jq`、`iproute2` 和 `/opt/cni/bin/` 下的 `ipvlan`、`host-local`，再按实际父接口和测试网段修改 [`subnet-example.json`](../script/test/subnet-example.json)。

```bash
sudo ./script/test/priv-net-run.sh ip addr
sudo ./script/test/docker-run.sh busybox ip addr  # 需要本机 Docker，前台运行
```

脚本默认只执行 `basic-test.conf`，从仓库 `bin/` 和 `/opt/cni/bin/` 查找插件。可用 `CNI_PATH` 指定其他绝对路径，或用 `NETCONFPATH` 显式指定独立的测试配置目录（读取其中所有 `.conf`，不要指向集群配置）。

`cleanup.sh` 只清除 `test-xnet` 的委托缓存和 IPAM 分配记录。仅在测试容器与网络命名空间都已清理后使用，避免释放仍在使用的地址。

## 开发前提

建议使用 Linux 主机或 Linux 虚拟机进行网络测试，并准备：

- Go 工具链（版本以项目 `go.mod` 为准）和 Make。
- root 权限或等价的 `CAP_NET_ADMIN`、`CAP_NET_RAW` 能力。
- `iproute2`、网络命名空间工具，以及可用的 CNI 测试工具。
- 至少一个用于测试的父接口；多节点测试还需要可控的二层/三层网络环境。
- 独立测试网段。不要在生产节点上直接试验接口、路由、iptables 或 tc 规则。

网络插件会修改内核网络状态。测试前确认能恢复快照或重启测试节点，并为每次实验记录内核版本、网卡名、网段、MTU 和运行时版本。

## 推荐开发顺序

1. 先实现纯配置解析、地址/路由计算等不依赖内核的代码，并用表驱动测试覆盖边界。
2. 再实现 CNI 生命周期，优先保证错误回滚、状态持久化和幂等 `DEL`。
3. 在独立 netns 中验证单节点设备行为。
4. 最后在多节点 Kubernetes 环境验证 Agent、跨节点通信和策略。

不要在还没有可重复的单节点测试时，同时引入覆盖网络和 NetworkPolicy。

## 每次提交前

```bash
gofmt -w ./path/to/changed.go
make check smoke
git diff --check
```

将 `./path/to/changed.go` 替换为本次修改的 Go 文件路径。`make check` 需要 `jq`，但不会执行网络测试脚本。需要 root 或内核资源的测试应单独标记，避免普通单元测试隐式修改宿主机。

## CNI 手工验收清单

使用隔离的临时 netns 和测试配置，至少检查：

### ADD

- 配置版本、网络名、插件类型和必需字段校验失败时有清晰错误。
- 目标 netns 中出现期望接口，接口名、状态、MTU 和地址正确。
- 路由和网关符合选定数据面的语义。
- CNI 结果可被运行时解析，日志没有混入标准输出。
- `ADD` 中途失败后，本次创建的接口、地址、路由和状态可回滚。

### DEL

- 正常删除后没有遗留接口、地址、路由或状态文件。
- 重复执行 `DEL` 不报资源不存在类的致命错误。
- netns 已删除时仍能清理宿主侧状态。
- 使用与 `ADD` 一致的持久化信息，不依赖当前节点配置恰好未变化。

### CHECK 与重启

- 配置不匹配或网络状态损坏时能报告问题。
- CNI 插件或 Agent 重启后，已有 Pod 仍可删除。
- 并发或重复调用不会创建同名设备、重复地址或重复规则。

## 数据面验收矩阵

每种 macvlan、ipvlan L2/L3 模式都应独立记录以下结果：

| 场景 | 结果 | 备注 |
| --- | --- | --- |
| Pod → 同节点 Pod | 待测 | 记录接口模式与地址 |
| Pod → 跨节点 Pod | 待测 | 记录远端 Pod CIDR 路由及下一跳节点地址 |
| Pod → 节点 | 待测 | 注意 macvlan/ipvlan 的通信限制 |
| Pod → Service | 待测 | 记录路由、代理或策略影响 |
| Pod → 外部网络 | 待测 | 记录 SNAT/上游路由要求 |
| MTU 与路径边界 | 待测 | 记录底层网络 MTU、分片和 PMTU 行为 |
| Agent/CNI 重启 | 待测 | 检查恢复与清理 |

测试记录至少包含：测试拓扑、命令、预期结果、实际结果、失败日志和清理方式。不要只记录“Pod 为 Running”。

## 调试顺序

1. 检查 CNI 配置文件、插件二进制路径和运行时传入的环境变量。
2. 检查目标 netns 是否存在，以及接口是否创建在正确的命名空间。
3. 使用 `ip -d link`、`ip addr`、`ip route`、`ip neigh` 检查设备和路由。
4. 检查父接口、默认路由、MTU，以及底层网络是否允许所需流量。
5. 若使用 tc 或 iptables，分别检查规则的所有权和清理行为。
6. 最后再检查 Kubernetes 对象和 Agent 日志。

`xnetd` 使用 klog 输出结构化日志，写入标准错误。默认显示运行信息和错误；在 DaemonSet 的 `args` 中加 `-v=2` 可查看 Kubernetes 客户端的配置来源及回退原因。

CNI 插件的诊断日志只能写标准错误；标准输出留给 CNI 协议结果和错误。

## 代码约定

- 先校验外部输入，再进行内核或 Kubernetes API 操作。
- 错误应包含操作和资源上下文，但不泄漏不必要的凭据或完整敏感配置。
- 创建资源后记录清理责任；失败路径按逆序回滚。
- 所有 Linux 网络资源都要有明确的命名和所有权，避免清理其他插件的资源。
- 新增非平凡逻辑至少配一个单元测试或可重复的断言式验收。
- 文档中的“支持”必须对应可复现的测试结果；设计想法使用“规划/待验证”。
