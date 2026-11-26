// Modified for XNet.

package subnet

import (
	"fmt"
	"net"
)

func ipv4ToUint32(ip []byte) uint32 {
	return (uint32(ip[0]) << 24) | (uint32(ip[1]) << 16) | (uint32(ip[2]) << 8) | uint32(ip[3])
}

func uint32ToIPv4(i uint32) net.IP {
	return net.IPv4(byte(i>>24), byte(i>>16), byte(i>>8), byte(i))
}

// ParseIPv4CIDR parses one CIDR supported by the IPv4-only data plane.
func ParseIPv4CIDR(field, value string) (*net.IPNet, error) {
	_, network, err := net.ParseCIDR(value)
	if err == nil {
		if _, bits := network.Mask.Size(); bits == 32 {
			return network, nil
		}
	}
	return nil, fmt.Errorf("%s must be an IPv4 CIDR, got %q", field, value)
}

// NetworkInfo 计算本节点的 Pod 分配范围（含两端）、宿主机 xnet 接口地址和 ipvlan L2 网关。
// L2 模式下，Pod 和 xnet 接口都使用集群 PodCIDR 的掩码；NodeCIDR 只限定本节点的分配范围。
// L3/L3S 则使用节点掩码，预留本节点网络地址、xnet 地址和广播地址，不使用虚拟网关。
//
// L2 示例：集群 PodCIDR 为 172.24.0.0/21，按 /24 划分节点：
//
//	NodeCIDR         xnet 接口        Pod 分配范围
//	172.24.0.0/24    172.24.0.1/21    172.24.0.2 ~ 172.24.0.255（首段）
//	172.24.1.0/24    172.24.1.0/21    172.24.1.1 ~ 172.24.1.255（中间段示例）
//	172.24.7.0/24    172.24.7.0/21    172.24.7.1 ~ 172.24.7.254（末段，macvlan）
//	172.24.7.0/24    172.24.7.0/21    172.24.7.1 ~ 172.24.7.252（末段，ipvlan L2）
//
// 172.24.0.0 和 172.24.7.255 分别是集群网段的网络地址和广播地址，不分配。
// macvlan 以本节点的 xnet 地址为默认网关；ipvlan L2 在集群末段额外保留
// 172.24.7.253（Service 网关）和 172.24.7.254（默认网关）。
// 若 NodeCIDR 等于 PodCIDR，同一个节点同时应用首段和末段规则。
func NetworkInfo(conf *Config) (start, end net.IP, nodeAddr *net.IPNet, ipvlanGateway, ipvlanServiceGateway net.IP, err error) {
	podNet, err := ParseIPv4CIDR("podCIDR", conf.PodCIDR)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	nodeNet, err := ParseIPv4CIDR("nodeCIDR", conf.NodeCIDR)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	podBits, _ := podNet.Mask.Size()
	nodeBits, _ := nodeNet.Mask.Size()
	if nodeBits < podBits || !podNet.Contains(nodeNet.IP) {
		return nil, nil, nil, nil, nil, fmt.Errorf("nodeCIDR %s is outside podCIDR %s", nodeNet, podNet)
	}

	// 反转掩码得到主机位全为 1 的偏移，加到网段起始地址即可得到末地址。
	nodeIpv4Int := ipv4ToUint32(nodeNet.IP)
	nodeMaskInt := ^ipv4ToUint32(nodeNet.Mask)
	if conf.IPvlanL3() {
		if nodeMaskInt < 3 {
			return nil, nil, nil, nil, nil, fmt.Errorf("nodeCIDR %s has no addresses left for Pods", nodeNet)
		}
		return uint32ToIPv4(nodeIpv4Int + 2), uint32ToIPv4(nodeIpv4Int + nodeMaskInt - 1),
			&net.IPNet{IP: uint32ToIPv4(nodeIpv4Int + 1), Mask: nodeNet.Mask}, nil, nil, nil
	}

	podIpv4Int := ipv4ToUint32(podNet.IP)
	podMaskInt := ^ipv4ToUint32(podNet.Mask)

	// 每个节点的首个可用地址留给宿主机的 xnet 接口；首段还要跳过集群网段的网络地址。
	var rangeStartOff uint32 = 1
	if nodeIpv4Int == podIpv4Int {
		rangeStartOff++
	}
	// 末段跳过集群网段的广播地址；ipvlan L2 额外保留两个虚拟网关。
	var reservedEnd uint32
	if nodeIpv4Int+nodeMaskInt == podIpv4Int+podMaskInt {
		if conf.Master.Type == "macvlan" {
			reservedEnd = 1
		} else {
			reservedEnd = 3
		}
	}
	if nodeMaskInt < rangeStartOff+reservedEnd {
		return nil, nil, nil, nil, nil, fmt.Errorf("nodeCIDR %s has no addresses left for Pods", nodeNet)
	}
	ipvlanGW := uint32ToIPv4(podIpv4Int + podMaskInt - 1)
	ipvlanSvcGW := uint32ToIPv4(podIpv4Int + podMaskInt - 2)

	return uint32ToIPv4(nodeIpv4Int + rangeStartOff),
		uint32ToIPv4(nodeIpv4Int + nodeMaskInt - reservedEnd),
		&net.IPNet{IP: uint32ToIPv4(nodeIpv4Int + rangeStartOff - 1), Mask: podNet.Mask},
		ipvlanGW,
		ipvlanSvcGW,
		nil
}
