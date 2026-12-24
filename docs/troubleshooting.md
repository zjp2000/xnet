# XNet 故障排查

[项目首页](../README.md) · [部署与卸载](deployment.md) · [数据路径](datapath.md)

先记录源 Pod、目标 Pod、所在节点、Pod IP 和请求时间。用新的 TCP 连接依次访问目标 Pod IP 和 ClusterIP，保持后端与端口对应。每次只改变一个条件。

| 症状 | 第一处检查 | 判断依据 |
| --- | --- | --- |
| Agent 启动失败 | [节点初始化](#节点初始化) | 配置和接口是否已经发布 |
| Pod 卡在 ContainerCreating | [CNI 与 IPAM](#cni-与-ipam) | Events 中第一个 ADD 错误 |
| 同节点不通 | [接口](#路由与接口)与目标 Pod 的 INPUT | 同节点直投可能完全绕过宿主机过滤链 |
| 跨节点单向不通 | [双向路由](#路由与接口)与两端策略 | 返回路由也要成立 |
| 只有 Service 或外网失败 | [地址转换](#service-与出口) | 对照原始目的地址、实际后端和出接口 |
| 选择器看似正确却未放行 | [策略与登记](#策略与登记) | 目标方向、实际地址集合和链计数 |
| 卸载后仍有路由 | [安全停用步骤](deployment.md#安全停用步骤) | Helm 不负责逐节点清理 |

## 节点初始化

管理机使用目标集群的 Context。kind 保留环境使用本次专用 kubeconfig 和实际 Context。下例按默认 Namespace 编写。

```bash
CTX=xnet-test
kubectl --context="$CTX" get nodes -o wide
kubectl --context="$CTX" -n kube-system get pods -l app=xnet -o wide
kubectl --context="$CTX" -n kube-system logs -l app=xnet --prefix --tail=100
kubectl --context="$CTX" -n kube-system get cm kubeadm-config -o yaml
```

对照[安装前检查](deployment.md#部署前)确认 Node.spec.podCIDR、InternalIP、父接口和 kubeadm 网段。缺少本机 PodCIDR 时 Agent 会等待。若策略启动失败，先查 netns 挂载、setns 权限和策略缓存同步。若出现路由冲突，先找出冲突条目的所有者。不要手工写入 subnet 文件跳过初始化。

## CNI 与 IPAM

```bash
NS=xnet-demo
POD=client
kubectl --context="$CTX" -n "$NS" describe pod "$POD"
kubectl --context="$CTX" -n "$NS" get pod "$POD" -o wide
```

记录调度节点后进入该节点的宿主机环境。kind 中节点是容器，可从管理机用 `docker exec -it <节点容器名> sh` 进入，已是 root 时省略 sudo。

```bash
sudo cat /run/xnet/subnet.json
sudo cat /etc/cni/net.d/10-xnet.conflist
sudo ls -l /opt/cni/bin/{xnet,ipvlan,host-local}
sudo ls -la /var/lib/cni/xnet /var/lib/cni/networks
```

- **读取配置失败**。检查 Agent 日志与配置发布时间。确认运行时的 CNI 目录和节点挂载一致。
- **地址耗尽**。从 conflist 确定网络名，对照该网络租约、节点 CIDR、实际 sandbox 与委托缓存。此前 DEL 失败时先修复原因并让运行时重试。不要批量删除 IPAM 或委托缓存。
- **等待策略确认失败**。查看本次 Pod UID、容器权限和 netns 身份。ADD 超时回滚后登记可能已消失，应同时保留出错时段日志。
- **CHECK 失败**。先核对运行时是否提供成功 ADD 的 `prevResult`。CHECK 通过仍要单独验证路由与策略。

## 路由与接口

以下命令使用[示例拓扑](datapath.md#拓扑与地址规划)。替换实际网段和 Pod IP。`NETNS` 取自目标节点本次 Endpoint 登记中的 netns 路径，核对 UID 和 inode 后再使用。未开启策略时从运行时确定 sandbox 的网络命名空间。没有策略表是预期行为。

在对应节点和 Pod netns 中分别查看状态（使用一条新连接验证路径，避免复用 conntrack 上的观测）：

```bash
sudo ip -d addr show dev xnet
sudo ip -4 route show table main proto 200
sudo ip -4 route show table main match 172.24.1.0/24
sudo ip -4 route show table main root 172.24.1.0/24
sudo ip -4 route get 172.24.1.2
sudo nft list table ip xnet_nat
sudo nft list table ip kube-proxy
sudo nft list table inet xnet_policy
sudo nsenter --net="$NETNS" -- ip -d addr show dev eth0
sudo nsenter --net="$NETNS" -- ip route show
sudo nsenter --net="$NETNS" -- ip neigh show
```

节点 A 到 B1 应经 B 的 InternalIP 和指定父接口。节点 B 对 A1 做反向检查。若同节点不通，先确认 Pod 地址、`default dev eth0 scope link` 和应用监听端口，再查 Pod 侧规则。

- 遇到路由冲突先检查同前缀与更具体条目的协议、网关、设备、metric 和归属。确认没有并发路由管理器。不要用批量清表解决冲突。检查 Node 的 PodCIDR 和 InternalIP，再观察下一轮重试。

## Service 与出口

```bash
SVC=my-service
kubectl --context="$CTX" -n "$NS" get svc "$SVC" -o yaml
kubectl --context="$CTX" -n "$NS" get endpointslice -l "kubernetes.io/service-name=$SVC" -o wide
```

1. 用实际后端 IP 和 targetPort 验证应用，再用 ClusterIP 和 Service 端口请求。后端本身不可达时先排除监听、路由与策略。
2. 在源节点检查 `ip kube-proxy` 的 DNAT 和 `ip xnet_nat` 的计数。对比请求前后新连接的计数差。不同 Pod 的本地后端通常命中回流 SNAT，远端后端不应命中该规则。自访可能由 kube-proxy 先完成转换。
3. 外网失败时在源节点对外部 IP 执行 `ip -4 route get`。若出口和父接口不同，检查上游回程或实际出口的 NAT。用受控回显服务确认对端看到的源 IP。

## 策略与登记

```bash
kubectl --context="$CTX" -n "$NS" get pods --show-labels -o wide
kubectl --context="$CTX" -n "$NS" get networkpolicy -o yaml
kubectl --context="$CTX" get namespaces --show-labels
```

在节点上用 `sudo ls -la /run/xnet/subnet.json.policy` 查看默认登记目录，实际以 `policyDir` 为准。按上文设置 `NETNS`。

在相关节点检查宿主机 map、规则和计数，必要时用对应 Endpoint 的 `NetNS` 进入同节点 Pod：

```bash
sudo nft -a list table inet xnet_policy
sudo nft list map inet xnet_policy egress_by_pod_ip
sudo nft list map inet xnet_policy ingress_by_pod_ip
sudo nsenter --net="$NETNS" -- nft -a list table inet xnet_policy
```

先用 Pod IP 查询两个方向 Map：`return` 表示该方向不隔离，`goto` 指向当前组合，IP 缺失表示未批准。查看对应 `ig_*` / `eg_*` 链的规则和引用的 Peer/NamedPort Set（Pod netns 则查看固定 `incoming` / `outgoing`）。同节点直投与本地 Service 回流应分别检查 Pod 和宿主机路径。不要假定同 Namespace 的 Pod 共享相同组合。

有 NetworkPolicy API 对象不等于两侧规则都已安装。卡在 ADD 时检查目标节点 Agent 日志、配置中 `policyDir` 和登记的 UID / netns。开启策略后，不要为了排障放宽业务容器权限。

如果请求仍失败，分别检查源 Egress 与目标 Ingress。先确认对端标签和 Namespace，再核对命名端口解析与 Service DNAT 后的实际端口。用[最小实验](../examples/network-policy/README.md)区分 DNS、应用故障与策略拒绝。
