# XNet NetworkPolicy：集群 nftables 规则实录

在 `kubernetes-admin@kubernetes`（Kubernetes `v1.35.10`）更新 XNet、应用下方清单并验证连通性后，于 **2026-12-02T17:03:30+08:00** 采集。XNet 镜像为 `192.168.20.1/library/xnet:0794c1a-nft-snapshot`（`sha256:1e59678f85e4ed37347e27d7acdb95f06e87da11b1e3caf1f1ced3845cd3a8ba`），使用 IPvLAN L3S 和 `-network-policy`；采集端 `nft` 为 `v1.1.5`。

下方是 **3 个宿主机 + 4 个 Pod netns** 中 `nft -a list table inet xnet_policy` 的完整原始输出：set 成员、verdict map、规则句柄和计数器均未省略。这 7 张同名表位于不同 netns，只用于阅读比对，不能合并后作为一份 `nft -f` 配置加载。`kube-proxy` 和 NAT 的其他表不在本次采集范围内。

> 此实录保留采集时的对象名；当前版本的命名见 [NetworkPolicy 指南](../../docs/network-policy.md#宿主机侧与-pod-侧的链结构)。

## 拓扑

| 命名空间 | Pod | Pod IP | 节点 |
| --- | --- | --- | --- |
| `xnet-nft-demo` | `client` | `10.244.1.19` | `debian-192-168-30-2` |
| `xnet-nft-demo` | `web-local` | `10.244.1.20` | `debian-192-168-30-2` |
| `xnet-nft-demo` | `web-remote` | `10.244.2.10` | `debian-192-168-30-3` |
| `xnet-nft-peer` | `metrics` | `10.244.2.11` | `debian-192-168-30-3` |

Service `web` 的 ClusterIP 是 `10.96.0.45:8090`，转发到两个 Web Pod 的命名端口 `http`（TCP `8080`）。

## 在规则中找什么

| NetworkPolicy | 从哪条规则看起 |
| --- | --- |
| `default-deny` | `isolated_*` 是被隔离的本地 Pod IP；对命中的 Pod，未匹配回包或允许规则就走到 `counter drop`。 |
| `client-to-web` | 搜 `peer_port_`：源宿主机的 TCP 8080 三元组 set 包含两个 Web Pod；源 Pod 表里同一个 set 只有本节点的 Web Pod。 |
| `web-from-client` | 看 `incoming_*` 或 Pod 表的 `incoming`，其中 TCP `8080` 规则同时匹配 Web 的目的 IP 和客户端的源 IP。 |
| `client-to-metrics` | 搜 `tcp dport 9090`：跨 Namespace 的选择器匹配到 `metrics` IP，源宿主机的对端 set 有该成员，`client` Pod 表中的副本为空，因为 `metrics` 不在本节点。 |
| `client-to-external` | 搜 `8443-8445`：同一条规则匹配 `198.51.100.0/24`，排除 `198.51.100.128/25`。地址为文档专用网段，只核对生成规则，未测试外网连通性。 |

没有被策略隔离的 `metrics` 在所在宿主机的两个 verdict map 中对应 `return`。同节点直连的拒绝计数出现在目标 Pod 的 `incoming`，跨节点的 Ingress 拒绝计数出现在目标宿主机的 `incoming_*`。

## 连通性验证

```text
client -> same-node web:8080: PASS (web-local)
client -> cross-node web:8080: PASS (web-remote)
client -> cross-namespace metrics:9090: PASS (metrics)
client -> ClusterIP:8090: PASS (backends seen: web-local,web-remote)
metrics -> same-node web:8080: PASS (timed out)
metrics -> cross-node web:8080: PASS (timed out)
web -> metrics:9090 (default Egress deny): PASS (timed out)
```

## 完整 nftables 输出

### 宿主机 debian-192-168-30-2

通过同节点的 XNet Agent `kube-xnet-ds-gd56k`（`hostNetwork`）读取。

```nft
table inet xnet_policy { # handle 39
	map egress_dispatch { # handle 6
		type ipv4_addr : verdict
		elements = { 10.244.1.19 : goto outgoing_1392c1f473f10c50e8fa0d748ebd978d,
			     10.244.1.20 : goto outgoing_1392c1f473f10c50e8fa0d748ebd978d }
	}

	map ingress_dispatch { # handle 7
		type ipv4_addr : verdict
		elements = { 10.244.1.19 : goto incoming_1392c1f473f10c50e8fa0d748ebd978d,
			     10.244.1.20 : goto incoming_1392c1f473f10c50e8fa0d748ebd978d }
	}

	set isolated_4c2155c9d6f0deb4fe97e71c0d675449 { # handle 18
		type ipv4_addr
		elements = { 10.244.1.19, 10.244.1.20 }
	}

	set isolated_e93e8275873c53c45f72554da9098154 { # handle 19
		type ipv4_addr
		elements = { 10.244.1.19, 10.244.1.20 }
	}

	set peer_3c1f44f10c3311ff8a7d07ffef46b3b8 { # handle 28
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set peer_408df5b812a8f5e8c5c296edcc185c1e { # handle 29
		type ipv4_addr
		elements = { 10.244.2.11 }
	}

	set peer_port_b51f3c95c76ea8bc0b5444d818758634 { # handle 30
		type ipv4_addr . inet_proto . inet_service
		elements = { 10.244.2.10 . tcp . 8080,
			     10.244.1.20 . tcp . 8080 }
	}

	set target_2864aa2ed35c4885901525c39d09740a { # handle 31
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set target_682d0b716a1204091f95ce3687ea3f26 { # handle 32
		type ipv4_addr
		elements = { 10.244.1.20 }
	}

	chain host_fwd { # handle 1
		type filter hook forward priority filter; policy accept;
		ip daddr 10.244.1.2-10.244.1.254 jump incoming # handle 8
	}

	chain host_in { # handle 2
		type filter hook input priority filter; policy accept;
		ip daddr 10.244.1.2-10.244.1.254 jump incoming # handle 9
	}

	chain host_out { # handle 3
		type filter hook output priority filter; policy accept;
		ip saddr 10.244.1.2-10.244.1.254 fib daddr type != local jump outgoing # handle 10
		ip saddr 10.244.1.2-10.244.1.254 ip daddr 10.244.1.2-10.244.1.254 jump incoming # handle 11
	}

	chain incoming { # handle 4
		ip daddr vmap @ingress_dispatch # handle 12
		counter packets 0 bytes 0 drop # handle 13
	}

	chain outgoing { # handle 5
		ip saddr vmap @egress_dispatch # handle 14
		counter packets 0 bytes 0 drop # handle 15
	}

	chain incoming_1392c1f473f10c50e8fa0d748ebd978d { # handle 16
		ip daddr != @isolated_4c2155c9d6f0deb4fe97e71c0d675449 return # handle 33
		ct direction reply ct state { established, related } return # handle 35
		ip daddr @target_682d0b716a1204091f95ce3687ea3f26 ip saddr @peer_3c1f44f10c3311ff8a7d07ffef46b3b8 tcp dport 8080 return # handle 36
		counter packets 2 bytes 120 drop # handle 37
	}

	chain outgoing_1392c1f473f10c50e8fa0d748ebd978d { # handle 17
		ip saddr != @isolated_e93e8275873c53c45f72554da9098154 return # handle 38
		ct direction reply ct state { established, related } return # handle 40
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return # handle 41
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr @peer_408df5b812a8f5e8c5c296edcc185c1e tcp dport 9090 return # handle 42
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr . meta l4proto . tcp dport @peer_port_b51f3c95c76ea8bc0b5444d818758634 return # handle 43
		counter packets 3 bytes 180 drop # handle 44
	}
}
```

### 宿主机 debian-192-168-30-3

通过同节点的 XNet Agent `kube-xnet-ds-z2l5h`（`hostNetwork`）读取。

```nft
table inet xnet_policy { # handle 41
	map egress_dispatch { # handle 6
		type ipv4_addr : verdict
		elements = { 10.244.2.10 : goto outgoing_1392c1f473f10c50e8fa0d748ebd978d,
			     10.244.2.11 : return }
	}

	map ingress_dispatch { # handle 7
		type ipv4_addr : verdict
		elements = { 10.244.2.10 : goto incoming_1392c1f473f10c50e8fa0d748ebd978d,
			     10.244.2.11 : return }
	}

	set isolated_4c2155c9d6f0deb4fe97e71c0d675449 { # handle 18
		type ipv4_addr
		elements = { 10.244.2.10 }
	}

	set isolated_e93e8275873c53c45f72554da9098154 { # handle 19
		type ipv4_addr
		elements = { 10.244.2.10 }
	}

	set peer_3c1f44f10c3311ff8a7d07ffef46b3b8 { # handle 28
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set peer_408df5b812a8f5e8c5c296edcc185c1e { # handle 29
		type ipv4_addr
		elements = { 10.244.2.11 }
	}

	set peer_port_b51f3c95c76ea8bc0b5444d818758634 { # handle 30
		type ipv4_addr . inet_proto . inet_service
		elements = { 10.244.2.10 . tcp . 8080,
			     10.244.1.20 . tcp . 8080 }
	}

	set target_2864aa2ed35c4885901525c39d09740a { # handle 31
		type ipv4_addr
	}

	set target_682d0b716a1204091f95ce3687ea3f26 { # handle 32
		type ipv4_addr
		elements = { 10.244.2.10 }
	}

	chain host_fwd { # handle 1
		type filter hook forward priority filter; policy accept;
		ip daddr 10.244.2.2-10.244.2.254 jump incoming # handle 8
	}

	chain host_in { # handle 2
		type filter hook input priority filter; policy accept;
		ip daddr 10.244.2.2-10.244.2.254 jump incoming # handle 9
	}

	chain host_out { # handle 3
		type filter hook output priority filter; policy accept;
		ip saddr 10.244.2.2-10.244.2.254 fib daddr type != local jump outgoing # handle 10
		ip saddr 10.244.2.2-10.244.2.254 ip daddr 10.244.2.2-10.244.2.254 jump incoming # handle 11
	}

	chain incoming { # handle 4
		ip daddr vmap @ingress_dispatch # handle 12
		counter packets 0 bytes 0 drop # handle 13
	}

	chain outgoing { # handle 5
		ip saddr vmap @egress_dispatch # handle 14
		counter packets 0 bytes 0 drop # handle 15
	}

	chain incoming_1392c1f473f10c50e8fa0d748ebd978d { # handle 16
		ip daddr != @isolated_4c2155c9d6f0deb4fe97e71c0d675449 return # handle 33
		ct direction reply ct state { established, related } return # handle 35
		ip daddr @target_682d0b716a1204091f95ce3687ea3f26 ip saddr @peer_3c1f44f10c3311ff8a7d07ffef46b3b8 tcp dport 8080 return # handle 36
		counter packets 0 bytes 0 drop # handle 37
	}

	chain outgoing_1392c1f473f10c50e8fa0d748ebd978d { # handle 17
		ip saddr != @isolated_e93e8275873c53c45f72554da9098154 return # handle 38
		ct direction reply ct state { established, related } return # handle 40
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return # handle 41
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr @peer_408df5b812a8f5e8c5c296edcc185c1e tcp dport 9090 return # handle 42
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr . meta l4proto . tcp dport @peer_port_b51f3c95c76ea8bc0b5444d818758634 return # handle 43
		counter packets 0 bytes 0 drop # handle 44
	}
}
```

### 宿主机 debian-192-168-30-1

通过同节点的 XNet Agent `kube-xnet-ds-l4j58`（`hostNetwork`）读取。

```nft
table inet xnet_policy { # handle 39
	map egress_dispatch { # handle 6
		type ipv4_addr : verdict
	}

	map ingress_dispatch { # handle 7
		type ipv4_addr : verdict
	}

	set isolated_4c2155c9d6f0deb4fe97e71c0d675449 { # handle 18
		type ipv4_addr
	}

	set isolated_e93e8275873c53c45f72554da9098154 { # handle 19
		type ipv4_addr
	}

	set peer_3c1f44f10c3311ff8a7d07ffef46b3b8 { # handle 28
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set peer_408df5b812a8f5e8c5c296edcc185c1e { # handle 29
		type ipv4_addr
		elements = { 10.244.2.11 }
	}

	set peer_port_b51f3c95c76ea8bc0b5444d818758634 { # handle 30
		type ipv4_addr . inet_proto . inet_service
		elements = { 10.244.2.10 . tcp . 8080,
			     10.244.1.20 . tcp . 8080 }
	}

	set target_2864aa2ed35c4885901525c39d09740a { # handle 31
		type ipv4_addr
	}

	set target_682d0b716a1204091f95ce3687ea3f26 { # handle 32
		type ipv4_addr
	}

	chain host_fwd { # handle 1
		type filter hook forward priority filter; policy accept;
		ip daddr 10.244.0.2-10.244.0.254 jump incoming # handle 8
	}

	chain host_in { # handle 2
		type filter hook input priority filter; policy accept;
		ip daddr 10.244.0.2-10.244.0.254 jump incoming # handle 9
	}

	chain host_out { # handle 3
		type filter hook output priority filter; policy accept;
		ip saddr 10.244.0.2-10.244.0.254 fib daddr type != local jump outgoing # handle 10
		ip saddr 10.244.0.2-10.244.0.254 ip daddr 10.244.0.2-10.244.0.254 jump incoming # handle 11
	}

	chain incoming { # handle 4
		ip daddr vmap @ingress_dispatch # handle 12
		counter packets 0 bytes 0 drop # handle 13
	}

	chain outgoing { # handle 5
		ip saddr vmap @egress_dispatch # handle 14
		counter packets 0 bytes 0 drop # handle 15
	}

	chain incoming_1392c1f473f10c50e8fa0d748ebd978d { # handle 16
		ip daddr != @isolated_4c2155c9d6f0deb4fe97e71c0d675449 return # handle 33
		ct direction reply ct state { established, related } return # handle 35
		ip daddr @target_682d0b716a1204091f95ce3687ea3f26 ip saddr @peer_3c1f44f10c3311ff8a7d07ffef46b3b8 tcp dport 8080 return # handle 36
		counter packets 0 bytes 0 drop # handle 37
	}

	chain outgoing_1392c1f473f10c50e8fa0d748ebd978d { # handle 17
		ip saddr != @isolated_e93e8275873c53c45f72554da9098154 return # handle 38
		ct direction reply ct state { established, related } return # handle 40
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return # handle 41
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr @peer_408df5b812a8f5e8c5c296edcc185c1e tcp dport 9090 return # handle 42
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr . meta l4proto . tcp dport @peer_port_b51f3c95c76ea8bc0b5444d818758634 return # handle 43
		counter packets 0 bytes 0 drop # handle 44
	}
}
```

### Pod xnet-nft-demo/client

Pod IP `10.244.1.19`；在同节点的 XNet Agent 中按 Pod UID 找到登记的 netns，再用 `nsenter --net=… -- nft -a list table inet xnet_policy` 读取。

```nft
table inet xnet_policy { # handle 2
	set isolated_4c2155c9d6f0deb4fe97e71c0d675449 { # handle 5
		type ipv4_addr
		elements = { 10.244.1.19, 10.244.1.20 }
	}

	set isolated_e93e8275873c53c45f72554da9098154 { # handle 6
		type ipv4_addr
		elements = { 10.244.1.19, 10.244.1.20 }
	}

	set peer_3c1f44f10c3311ff8a7d07ffef46b3b8 { # handle 7
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set peer_408df5b812a8f5e8c5c296edcc185c1e { # handle 8
		type ipv4_addr
	}

	set peer_port_b51f3c95c76ea8bc0b5444d818758634 { # handle 9
		type ipv4_addr . inet_proto . inet_service
		elements = { 10.244.1.20 . tcp . 8080 }
	}

	set target_2864aa2ed35c4885901525c39d09740a { # handle 10
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set target_682d0b716a1204091f95ce3687ea3f26 { # handle 11
		type ipv4_addr
		elements = { 10.244.1.20 }
	}

	chain incoming { # handle 1
		ip daddr != @isolated_4c2155c9d6f0deb4fe97e71c0d675449 return # handle 12
		ct direction reply ct state { established, related } return # handle 14
		ip daddr @target_682d0b716a1204091f95ce3687ea3f26 ip saddr @peer_3c1f44f10c3311ff8a7d07ffef46b3b8 tcp dport 8080 return # handle 15
		counter packets 0 bytes 0 drop # handle 16
	}

	chain outgoing { # handle 2
		ip saddr != @isolated_e93e8275873c53c45f72554da9098154 return # handle 17
		ct direction reply ct state { established, related } return # handle 19
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return # handle 20
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr @peer_408df5b812a8f5e8c5c296edcc185c1e tcp dport 9090 return # handle 21
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr . meta l4proto . tcp dport @peer_port_b51f3c95c76ea8bc0b5444d818758634 return # handle 22
		counter packets 0 bytes 0 drop # handle 23
	}

	chain pod_in { # handle 3
		type filter hook input priority filter; policy accept;
		iifname "eth0" meta nfproto ipv6 drop # handle 24
		iifname "eth0" ip saddr 10.244.1.2-10.244.1.254 jump incoming # handle 25
	}

	chain pod_out { # handle 4
		type filter hook output priority filter; policy accept;
		oifname "eth0" meta nfproto ipv6 drop # handle 26
		oifname "eth0" ip saddr != 10.244.1.19 counter packets 0 bytes 0 drop # handle 27
		oifname "eth0" ip daddr 10.244.1.2-10.244.1.254 jump outgoing # handle 28
	}
}
```

### Pod xnet-nft-demo/web-local

Pod IP `10.244.1.20`；在同节点的 XNet Agent 中按 Pod UID 找到登记的 netns，再用 `nsenter --net=… -- nft -a list table inet xnet_policy` 读取。

```nft
table inet xnet_policy { # handle 2
	set isolated_4c2155c9d6f0deb4fe97e71c0d675449 { # handle 5
		type ipv4_addr
		elements = { 10.244.1.19, 10.244.1.20 }
	}

	set isolated_e93e8275873c53c45f72554da9098154 { # handle 6
		type ipv4_addr
		elements = { 10.244.1.19, 10.244.1.20 }
	}

	set peer_3c1f44f10c3311ff8a7d07ffef46b3b8 { # handle 7
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set peer_408df5b812a8f5e8c5c296edcc185c1e { # handle 8
		type ipv4_addr
	}

	set peer_port_b51f3c95c76ea8bc0b5444d818758634 { # handle 9
		type ipv4_addr . inet_proto . inet_service
		elements = { 10.244.1.20 . tcp . 8080 }
	}

	set target_2864aa2ed35c4885901525c39d09740a { # handle 10
		type ipv4_addr
		elements = { 10.244.1.19 }
	}

	set target_682d0b716a1204091f95ce3687ea3f26 { # handle 11
		type ipv4_addr
		elements = { 10.244.1.20 }
	}

	chain incoming { # handle 1
		ip daddr != @isolated_4c2155c9d6f0deb4fe97e71c0d675449 return # handle 12
		ct direction reply ct state { established, related } return # handle 14
		ip daddr @target_682d0b716a1204091f95ce3687ea3f26 ip saddr @peer_3c1f44f10c3311ff8a7d07ffef46b3b8 tcp dport 8080 return # handle 15
		counter packets 0 bytes 0 drop # handle 16
	}

	chain outgoing { # handle 2
		ip saddr != @isolated_e93e8275873c53c45f72554da9098154 return # handle 17
		ct direction reply ct state { established, related } return # handle 19
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return # handle 20
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr @peer_408df5b812a8f5e8c5c296edcc185c1e tcp dport 9090 return # handle 21
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr . meta l4proto . tcp dport @peer_port_b51f3c95c76ea8bc0b5444d818758634 return # handle 22
		counter packets 0 bytes 0 drop # handle 23
	}

	chain pod_in { # handle 3
		type filter hook input priority filter; policy accept;
		iifname "eth0" meta nfproto ipv6 drop # handle 24
		iifname "eth0" ip saddr 10.244.1.2-10.244.1.254 jump incoming # handle 25
	}

	chain pod_out { # handle 4
		type filter hook output priority filter; policy accept;
		oifname "eth0" meta nfproto ipv6 drop # handle 26
		oifname "eth0" ip saddr != 10.244.1.20 counter packets 0 bytes 0 drop # handle 27
		oifname "eth0" ip daddr 10.244.1.2-10.244.1.254 jump outgoing # handle 28
	}
}
```

### Pod xnet-nft-demo/web-remote

Pod IP `10.244.2.10`；在同节点的 XNet Agent 中按 Pod UID 找到登记的 netns，再用 `nsenter --net=… -- nft -a list table inet xnet_policy` 读取。

```nft
table inet xnet_policy { # handle 2
	set isolated_4c2155c9d6f0deb4fe97e71c0d675449 { # handle 5
		type ipv4_addr
		elements = { 10.244.2.10 }
	}

	set isolated_e93e8275873c53c45f72554da9098154 { # handle 6
		type ipv4_addr
		elements = { 10.244.2.10 }
	}

	set peer_3c1f44f10c3311ff8a7d07ffef46b3b8 { # handle 7
		type ipv4_addr
	}

	set peer_408df5b812a8f5e8c5c296edcc185c1e { # handle 8
		type ipv4_addr
		elements = { 10.244.2.11 }
	}

	set peer_port_b51f3c95c76ea8bc0b5444d818758634 { # handle 9
		type ipv4_addr . inet_proto . inet_service
		elements = { 10.244.2.10 . tcp . 8080 }
	}

	set target_2864aa2ed35c4885901525c39d09740a { # handle 10
		type ipv4_addr
	}

	set target_682d0b716a1204091f95ce3687ea3f26 { # handle 11
		type ipv4_addr
		elements = { 10.244.2.10 }
	}

	chain incoming { # handle 1
		ip daddr != @isolated_4c2155c9d6f0deb4fe97e71c0d675449 return # handle 12
		ct direction reply ct state { established, related } return # handle 14
		ip daddr @target_682d0b716a1204091f95ce3687ea3f26 ip saddr @peer_3c1f44f10c3311ff8a7d07ffef46b3b8 tcp dport 8080 return # handle 15
		counter packets 2 bytes 120 drop # handle 16
	}

	chain outgoing { # handle 2
		ip saddr != @isolated_e93e8275873c53c45f72554da9098154 return # handle 17
		ct direction reply ct state { established, related } return # handle 19
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr 198.51.100.0/24 ip daddr != 198.51.100.128/25 tcp dport 8443-8445 return # handle 20
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr @peer_408df5b812a8f5e8c5c296edcc185c1e tcp dport 9090 return # handle 21
		ip saddr @target_2864aa2ed35c4885901525c39d09740a ip daddr . meta l4proto . tcp dport @peer_port_b51f3c95c76ea8bc0b5444d818758634 return # handle 22
		counter packets 0 bytes 0 drop # handle 23
	}

	chain pod_in { # handle 3
		type filter hook input priority filter; policy accept;
		iifname "eth0" meta nfproto ipv6 drop # handle 24
		iifname "eth0" ip saddr 10.244.2.2-10.244.2.254 jump incoming # handle 25
	}

	chain pod_out { # handle 4
		type filter hook output priority filter; policy accept;
		oifname "eth0" meta nfproto ipv6 drop # handle 26
		oifname "eth0" ip saddr != 10.244.2.10 counter packets 0 bytes 0 drop # handle 27
		oifname "eth0" ip daddr 10.244.2.2-10.244.2.254 jump outgoing # handle 28
	}
}
```

### Pod xnet-nft-peer/metrics

Pod IP `10.244.2.11`；在同节点的 XNet Agent 中按 Pod UID 找到登记的 netns，再用 `nsenter --net=… -- nft -a list table inet xnet_policy` 读取。

```nft
table inet xnet_policy { # handle 2
	chain incoming { # handle 1
		return # handle 5
	}

	chain outgoing { # handle 2
		return # handle 6
	}

	chain pod_in { # handle 3
		type filter hook input priority filter; policy accept;
		iifname "eth0" meta nfproto ipv6 drop # handle 7
		iifname "eth0" ip saddr 10.244.2.2-10.244.2.254 jump incoming # handle 8
	}

	chain pod_out { # handle 4
		type filter hook output priority filter; policy accept;
		oifname "eth0" meta nfproto ipv6 drop # handle 9
		oifname "eth0" ip saddr != 10.244.2.11 counter packets 0 bytes 0 drop # handle 10
		oifname "eth0" ip daddr 10.244.2.2-10.244.2.254 jump outgoing # handle 11
	}
}
```

## 实际应用的 Kubernetes 清单

下方是完整清单（2 个 Namespace、4 个 Pod、1 个 Service、5 条 NetworkPolicy）。在其他测试集群复现时，需要按环境修改 `nodeName` 和测试镜像地址，并确保 XNet 已启用策略。

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: xnet-nft-demo
  labels:
    pod-security.kubernetes.io/enforce: restricted
---
apiVersion: v1
kind: Namespace
metadata:
  name: xnet-nft-peer
  labels:
    pod-security.kubernetes.io/enforce: restricted
    xnet-nft-snapshot: peer
---
apiVersion: v1
kind: Pod
metadata:
  name: client
  namespace: xnet-nft-demo
  labels:
    role: client
spec:
  nodeName: debian-192-168-30-2
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: client
      image: 192.168.20.1/library/xnet-test:busybox-1.37
      command: ["sleep", "86400"]
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
---
apiVersion: v1
kind: Pod
metadata:
  name: web-local
  namespace: xnet-nft-demo
  labels:
    role: web
spec:
  nodeName: debian-192-168-30-2
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: web
      image: 192.168.20.1/library/xnet-test:busybox-1.37
      command:
        - sh
        - -ec
        - mkdir -p /tmp/www; echo web-local > /tmp/www/index.html; exec httpd -f -p 8080 -h /tmp/www
      ports:
        - {name: http, containerPort: 8080, protocol: TCP}
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
---
apiVersion: v1
kind: Pod
metadata:
  name: web-remote
  namespace: xnet-nft-demo
  labels:
    role: web
spec:
  nodeName: debian-192-168-30-3
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: web
      image: 192.168.20.1/library/xnet-test:busybox-1.37
      command:
        - sh
        - -ec
        - mkdir -p /tmp/www; echo web-remote > /tmp/www/index.html; exec httpd -f -p 8080 -h /tmp/www
      ports:
        - {name: http, containerPort: 8080, protocol: TCP}
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
---
apiVersion: v1
kind: Pod
metadata:
  name: metrics
  namespace: xnet-nft-peer
  labels:
    role: metrics
spec:
  nodeName: debian-192-168-30-3
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: metrics
      image: 192.168.20.1/library/xnet-test:busybox-1.37
      command:
        - sh
        - -ec
        - mkdir -p /tmp/www; echo metrics > /tmp/www/index.html; exec httpd -f -p 9090 -h /tmp/www
      ports:
        - {name: metrics, containerPort: 9090, protocol: TCP}
      securityContext:
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
---
apiVersion: v1
kind: Service
metadata:
  name: web
  namespace: xnet-nft-demo
spec:
  selector:
    role: web
  ports:
    - {name: http, protocol: TCP, port: 8090, targetPort: http}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: default-deny
  namespace: xnet-nft-demo
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: client-to-web
  namespace: xnet-nft-demo
spec:
  podSelector:
    matchLabels: {role: client}
  policyTypes: [Egress]
  egress:
    - to:
        - podSelector:
            matchLabels: {role: web}
      ports:
        - {protocol: TCP, port: http}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: web-from-client
  namespace: xnet-nft-demo
spec:
  podSelector:
    matchLabels: {role: web}
  policyTypes: [Ingress]
  ingress:
    - from:
        - podSelector:
            matchLabels: {role: client}
      ports:
        - {protocol: TCP, port: 8080}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: client-to-metrics
  namespace: xnet-nft-demo
spec:
  podSelector:
    matchLabels: {role: client}
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector:
            matchLabels: {xnet-nft-snapshot: peer}
          podSelector:
            matchLabels: {role: metrics}
      ports:
        - {protocol: TCP, port: 9090}
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: client-to-external
  namespace: xnet-nft-demo
spec:
  podSelector:
    matchLabels: {role: client}
  policyTypes: [Egress]
  egress:
    - to:
        - ipBlock:
            cidr: 198.51.100.0/24
            except: [198.51.100.128/25]
      ports:
        - {protocol: TCP, port: 8443, endPort: 8445}
```
